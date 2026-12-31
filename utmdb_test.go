package utmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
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
	"github.com/solomonsealed/icechunk-utm/warp"
	zarr "github.com/solomonsealed/zarr-go"
)

var ctx = context.Background()

func newDB(t *testing.T) *DB {
	t.Helper()
	db, err := Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// surface is smooth everywhere, across the antimeridian and at the poles, so any
// cell's value can be checked from where the cell is.
func surface(lon, lat float64) float64 {
	sl, cl := math.Sincos(lon * math.Pi / 180)
	sp, cp := math.Sincos(lat * math.Pi / 180)
	return 100*cp*cl + 200*cp*sl + 300*sp
}

var elevation = Layer{Name: "surface", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01, Units: "m", Native: space.M25}

func always(lon, lat float64) (float64, bool) { return surface(lon, lat), true }

func TestCreateAndOpen(t *testing.T) {
	st := storage.NewMemory(nil)
	if _, err := Create(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	db, err := Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := s.Nodes()
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 64 { // the root, /layers and 62 zones
		t.Errorf("%d nodes", len(nodes))
	}

	plain := storage.NewMemory(nil)
	if _, err := icechunk.Create(ctx, plain, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, plain, nil); !errors.Is(err, ErrNotGrid) {
		t.Errorf("a plain repository: %v", err)
	}
}

// dying is memory storage that takes so many writes and then fails, as for a
// program that ends there.
type dying struct {
	*storage.Memory
	writes int
}

func (d *dying) Put(ctx context.Context, key string, data []byte, opts *storage.PutOptions) (string, error) {
	if d.writes == 0 {
		return "", errors.New("the program ended")
	}
	d.writes--
	return d.Memory.Put(ctx, key, data, opts)
}

// Wherever a Create is interrupted, the next one completes the grid. Until then
// there is none.
func TestCreateInterrupted(t *testing.T) {
	content := func(st storage.Storage) string {
		db, err := Open(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch("main"))
		if err != nil {
			t.Fatal(err)
		}
		nodes, err := s.Nodes()
		if err != nil {
			t.Fatal(err)
		}
		config, err := db.repo.Config(ctx)
		out := fmt.Sprint(config, err)
		for _, n := range nodes {
			out += fmt.Sprintf("%s %s\n", n.Path, n.ZarrMetadata)
		}
		return out
	}
	whole := storage.NewMemory(nil)
	if _, err := Create(ctx, whole, nil); err != nil {
		t.Fatal(err)
	}
	want := content(whole)
	for writes := 0; ; writes++ {
		st := storage.NewMemory(nil)
		_, err := Create(ctx, &dying{st, writes}, nil)
		if err == nil {
			if writes < 6 { // three files make the repository, and three commit the grid
				t.Errorf("Create made only %d writes", writes)
			}
			break
		}
		if _, err := Open(ctx, st, nil); !errors.Is(err, icechunk.ErrRepositoryNotFound) {
			t.Errorf("Open after %d writes: %v, want ErrRepositoryNotFound", writes, err)
		}
		if _, err := Create(ctx, st, nil); err != nil {
			t.Errorf("Create after %d writes: %v", writes, err)
			continue
		}
		if got := content(st); got != want {
			t.Errorf("the grid of the Create after %d writes differs:\n%s\nwant\n%s", writes, got, want)
		}
		if _, err := Create(ctx, st, nil); !errors.Is(err, icechunk.ErrAlreadyExists) {
			t.Errorf("another Create: %v, want ErrAlreadyExists", err)
		}
	}
}

// Create leaves every repository alone that isn't its own, or that has been
// used, also if it holds no grid.
func TestCreateInRepository(t *testing.T) {
	for name, make := range map[string]func(st storage.Storage) error{
		"without configuration": func(st storage.Storage) error {
			_, err := icechunk.Create(ctx, st, nil)
			return err
		},
		"with a tag": func(st storage.Storage) error {
			repo, err := createRepository(ctx, st, nil)
			if err != nil {
				return err
			}
			return repo.CreateTag(ctx, "mine", icechunk.InitialSnapshotID)
		},
		"with a commit on a branch": func(st storage.Storage) error {
			repo, err := createRepository(ctx, st, nil)
			if err != nil {
				return err
			}
			if err := repo.CreateBranch(ctx, "mine", icechunk.InitialSnapshotID); err != nil {
				return err
			}
			_, err = repo.Transaction(ctx, "mine", "a group", func(s *icechunk.Session) error { return s.CreateGroup(ctx, "/", nil) }, nil)
			return err
		},
	} {
		st := storage.NewMemory(nil)
		if err := make(st); err != nil {
			t.Fatal(err)
		}
		if _, err := Create(ctx, st, nil); !errors.Is(err, icechunk.ErrAlreadyExists) {
			t.Errorf("Create in a repository %s: %v, want ErrAlreadyExists", name, err)
		}
		if _, err := Open(ctx, st, nil); !errors.Is(err, ErrNotGrid) {
			t.Errorf("Open of a repository %s: %v, want ErrNotGrid", name, err)
		}
	}
}

func TestOpenReader(t *testing.T) {
	st := storage.NewMemory(nil)
	db, err := Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	main := icechunk.AtBranch("main")
	before, err := OpenReader(ctx, st, nil, main)
	if err != nil {
		t.Fatal(err)
	}
	old := before.SnapshotID()

	// Simulate a future grid version on main while retaining the old snapshot.
	w, err := db.repo.WritableSession(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.SetMetadata(ctx, "/", fmt.Appendf(nil, `{"zarr_format":3,"node_type":"group","attributes":{"utm:grid":{"version":%d}}}`, space.GridVersion+1)); err != nil {
		t.Fatal(err)
	}
	bad, err := w.Commit(ctx, "upgrade grid", nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range []icechunk.Version{main, icechunk.AtSnapshot(bad)} {
		if _, err := OpenReader(ctx, st, nil, v); !errors.Is(err, ErrNotGrid) {
			t.Errorf("open %s: got %v, want ErrNotGrid", v, err)
		}
	}
	after, err := OpenReader(ctx, st, nil, icechunk.AtSnapshot(old))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*Reader{before, after} {
		if r.SnapshotID() != old {
			t.Errorf("reader snapshot = %s, want %s", r.SnapshotID(), old)
		}
		for si, err := range r.Ancestry(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			if si.ID != old {
				t.Errorf("reader ancestry starts at %s, want %s", si.ID, old)
			}
			break
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := OpenReader(canceled, st, nil, icechunk.AtSnapshot(old)); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled open: got %v, want context.Canceled", err)
	}
}

// Grid62 keeps the same grid by other rules, so no way in may answer from its
// repositories. A version from before stays open.
func TestRefuseGrid62(t *testing.T) {
	st := storage.NewMemory(nil)
	db, err := Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	main := icechunk.AtBranch("main")
	own, err := db.Reader(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	w, err := db.repo.WritableSession(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.SetMetadata(ctx, "/", fmt.Appendf(nil, `{"zarr_format":3,"node_type":"group","attributes":{"utm:grid":{"version":%d},"grid62:version":1}}`, space.GridVersion)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(ctx, "grid62", nil); err != nil {
		t.Fatal(err)
	}
	for name, open := range map[string]func() error{
		"Open":       func() error { _, err := Open(ctx, st, nil); return err },
		"OpenReader": func() error { _, err := OpenReader(ctx, st, nil, main); return err },
		"DB.Reader":  func() error { _, err := db.Reader(ctx, main); return err },
	} {
		if err := open(); !errors.Is(err, ErrNotGrid) || !strings.Contains(err.Error(), "Grid62") {
			t.Errorf("%s: got %v, want ErrNotGrid that names Grid62", name, err)
		}
	}
	if _, err := db.Reader(ctx, icechunk.AtSnapshot(own.SnapshotID())); err != nil {
		t.Errorf("the version before: %v", err)
	}
}

// Open reads the root group's attributes before it knows what it opened. Those
// of this repository are a run of zeros, a few hundred bytes in storage, for
// which icechunk-go v0.3.0 allocated 8.4 GB.
func TestOpenCraftedRepository(t *testing.T) {
	st := storage.NewMemory(nil)
	repo, err := icechunk.Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := repo.WritableSession(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	doc := `{"zarr_format":3,"node_type":"group","attributes":"E+99999999` + strings.Repeat("0", 64_000) + `"}`
	if err := w.SetMetadata(ctx, "/", []byte(doc)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(ctx, "crafted", nil); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = Open(ctx, st, nil)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrNotGrid) {
		t.Errorf("got %v, want ErrNotGrid", err)
	}
	if n := (after.TotalAlloc - before.TotalAlloc) >> 20; n > 16 {
		t.Errorf("Open allocated %d MiB before it refused the repository", n)
	}
}

func TestCreateSplitsManifests(t *testing.T) {
	db := newDB(t)
	cfg, err := db.repo.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(cfg), "^y$") {
		t.Fatalf("stored config has no split rules: %v", cfg)
	}
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	// Northing 4,600,000 m (about 41.55°N on zone 33's meridian) is the edge
	// between rows 191 and 192 of 25 km chunks, which are in different splits.
	box := space.Box{West: 15, South: 41.45, East: 15.05, North: 41.65}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: source.Func{Box: box, At: always}}); err != nil {
		t.Fatal(err)
	}
	s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	path := arrayPath(33, "surface", space.M25, "surface")
	splits := map[[2]uint32]bool{}
	for e, err := range s.ChunkRefs(ctx, path) {
		if err != nil {
			t.Fatal(err)
		}
		splits[[2]uint32{e.Coords[0] / 64, e.Coords[1] / 64}] = true
	}
	if len(splits) != 2 {
		t.Fatalf("the box touches %d splits, want 2", len(splits))
	}
	n, err := s.Node(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(n.Array.Manifests); got != 2 {
		t.Errorf("%d manifests, want one per split (2)", got)
	}
}

func TestCreateLayer(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := s.Nodes()
	if err != nil {
		t.Fatal(err)
	}
	// 64, the layer's group, and in 62 zones: a group, then 5 levels of a group and an array.
	if want := 64 + 1 + 62*(1+5*2); len(nodes) != want {
		t.Errorf("%d nodes, want %d", len(nodes), want)
	}
	if err := db.CreateLayer(ctx, elevation); !errors.Is(err, ErrInvalidLayer) {
		t.Errorf("a second layer of the name: %v", err)
	}
	for name, l := range map[string]Layer{
		"bad name":       {Name: "a/b", DataType: "int32", Fill: int32(0), Native: space.M25},
		"no level":       {Name: "a", DataType: "int32", Fill: int32(0), Native: 37},
		"no fill":        {Name: "a", DataType: "int32", Native: space.M25},
		"string":         {Name: "a", DataType: "string", Native: space.M25},
		"large chunks":   {Name: "a", DataType: "float64", Native: space.M25, Dims: []Dim{{Name: "time", Size: 26, Chunk: 26}}},
		"bad dimension":  {Name: "a", DataType: "float32", Native: space.M25, Dims: []Dim{{Name: "x", Size: 2}}},
		"bad chunk":      {Name: "a", DataType: "float32", Native: space.M25, SpatialChunk: 300},
		"bad zone":       {Name: "a", DataType: "float32", Native: space.M25, Zones: []space.Zone{70}},
		"same variables": {Name: "a", DataType: "float32", Native: space.M25, Extra: []Variable{{Name: "a", DataType: "float32"}}},
		"bad aggregate":  {Name: "a", DataType: "float32", Native: space.M25, Aggregate: "median"},
	} {
		if err := db.CreateLayer(ctx, l); !errors.Is(err, ErrInvalidLayer) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// checkSurface reads every zone's window of a box and checks each cell: a value
// to the storage step where the source was in the box and the zone holds the
// cell, no data elsewhere.
func checkSurface(t *testing.T, db *DB, name string, box space.Box, want []space.Zone) {
	t.Helper()
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	east := box.East
	if box.West > box.East {
		east += 360
	}
	inBox := func(lon, lat float64) bool {
		return lat >= box.South && lat <= box.North && box.West+math.Mod(lon-box.West+720, 360) <= east
	}
	for _, z := range want {
		var w space.Window
		for _, c := range space.Cover(box, space.M25) {
			if c.Zone == z {
				w = c
			}
		}
		if w.Rows == 0 {
			t.Errorf("%s: zone %s isn't covered", name, z)
			continue
		}
		p, err := r.ReadWindow(ctx, "surface", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		vals := p.Float64s()
		g := w.Grid()
		have := 0
		for row := range g.Rows {
			for col := range g.Cols {
				x, y := g.Centre(row, col)
				lon, lat, err := g.CRS.Inverse(x, y)
				if err != nil {
					t.Fatal(err)
				}
				v := vals[row*g.Cols+col]
				held := z.Holds(lon, lat)
				switch {
				case inBox(lon, lat) && held:
					if math.Abs(v-surface(lon, lat)) > 0.0051 {
						t.Fatalf("%s zone %s at %g, %g: %g, want %g", name, z, lon, lat, v, surface(lon, lat))
					}
					have++
				case !math.IsNaN(v) && !nearEdge(z, lon, lat):
					t.Fatalf("%s zone %s at %g, %g: %g, want no data (in box %v, held %v)", name, z, lon, lat, v, inBox(lon, lat), held)
				}
			}
		}
		if have == 0 {
			t.Errorf("%s: zone %s holds no cells of the box", name, z)
		}
	}
}

// nearEdge allows for the mesh behind the hold test: cells within 0.1% of a cell
// of the edge of what a zone holds can fall either way.
func nearEdge(z space.Zone, lon, lat float64) bool {
	d := 0.025 / space.ParallelRadius(lat) * 180 / math.Pi
	return z.Holds(lon+d, lat) != z.Holds(lon-d, lat) || z.Holds(lon, lat+0.0000003) != z.Holds(lon, lat-0.0000003)
}

// The acceptance test: patches across every kind of boundary, each one commit.
func TestSeams(t *testing.T) {
	for _, c := range []struct {
		name string
		box  space.Box
		want []space.Zone
	}{
		{"32|33 at 60°N", space.Box{West: 11.95, South: 59.98, East: 12.05, North: 60.02}, []space.Zone{32, 33}},
		{"past the overlap", space.Box{West: 11.85, South: 59.99, East: 12.15, North: 60.01}, []space.Zone{32, 33}},
		{"the antimeridian", space.Box{West: 179.95, South: 10, East: -179.95, North: 10.05}, []space.Zone{1, 60}},
		{"the equator", space.Box{West: 14.95, South: -0.03, East: 15.05, North: 0.03}, []space.Zone{33}},
		{"84°N", space.Box{West: 9.9, South: 83.98, East: 10.1, North: 84.02}, []space.Zone{32, space.UPSNorth}},
		{"80°S", space.Box{West: 9.9, South: -80.02, East: 10.1, North: -79.98}, []space.Zone{32, space.UPSSouth}},
		{"the north pole", space.Box{West: -180, South: 89.98, East: 180, North: 90}, []space.Zone{space.UPSNorth}},
		{"the south pole", space.Box{West: -180, South: -90, East: 180, North: -89.98}, []space.Zone{space.UPSSouth}},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := newDB(t)
			if err := db.CreateLayer(ctx, elevation); err != nil {
				t.Fatal(err)
			}
			before := commits(t, db)
			res, err := db.Update(ctx, &UpdateOptions{Concurrency: 4}, Patch{Layer: "surface", Source: source.Func{Box: c.box, At: always}})
			if err != nil {
				t.Fatal(err)
			}
			if got := commits(t, db); got != before+1 {
				t.Errorf("%d commits", got-before)
			}
			for _, z := range c.want {
				if res.Chunks[z] == 0 {
					t.Errorf("zone %s got no chunks: %v", z, res.Chunks)
				}
			}
			if len(res.Chunks) != len(c.want) {
				t.Errorf("chunks in zones %v", res.Chunks)
			}
			checkSurface(t, db, c.name, c.box, c.want)
		})
	}
}

func commits(t *testing.T, db *DB) int {
	t.Helper()
	n := 0
	for _, err := range db.repo.Ancestry(ctx, icechunk.AtBranch(db.Branch)) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	return n
}

// countingStore counts what an update reads and writes in chunks/.
type countingStore struct {
	*storage.Memory
	reads, writes atomic.Int64
	readBytes     atomic.Int64
	writeBytes    atomic.Int64
}

func (c *countingStore) Get(ctx context.Context, key string, o *storage.GetOptions) ([]byte, error) {
	b, err := c.Memory.Get(ctx, key, o)
	if err == nil && strings.HasPrefix(key, "chunks/") {
		c.reads.Add(1)
		c.readBytes.Add(int64(len(b)))
	}
	return b, err
}

func (c *countingStore) Put(ctx context.Context, key string, data []byte, o *storage.PutOptions) (string, error) {
	if strings.HasPrefix(key, "chunks/") {
		c.writes.Add(1)
		c.writeBytes.Add(int64(len(data)))
	}
	return c.Memory.Put(ctx, key, data, o)
}

// A one-cell update reads one chunk and writes one chunk, however large the
// layer: this is what shards would break.
func TestUpdateBudget(t *testing.T) {
	st := &countingStore{Memory: storage.NewMemory(nil)}
	db, err := Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	// A chunk of real-looking values in zone 33.
	box := space.Box{West: 14.9, South: 47.05, East: 15.1, North: 47.15}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: source.Func{Box: box, At: always}}); err != nil {
		t.Fatal(err)
	}
	st.reads.Store(0)
	st.writes.Store(0)
	st.readBytes.Store(0)
	st.writeBytes.Store(0)
	// One cell: a box smaller than a cell at its centre.
	cell := space.Box{West: 15.00001, South: 47.1, East: 15.00001, North: 47.1}
	res, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: arrayCell{cell, 7}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks[33] != 1 || len(res.Chunks) != 1 {
		t.Errorf("chunks written: %v", res.Chunks)
	}
	if st.reads.Load() != 1 || st.writes.Load() != 1 {
		t.Errorf("%d chunk reads (%d bytes), %d chunk writes (%d bytes)", st.reads.Load(), st.readBytes.Load(), st.writes.Load(), st.writeBytes.Load())
	}
	t.Logf("one cell: read %d bytes, wrote %d bytes of chunks", st.readBytes.Load(), st.writeBytes.Load())
}

// arrayCell answers for the single cell nearest a box's corner.
type arrayCell struct {
	box space.Box
	v   float64
}

func (a arrayCell) Bounds(context.Context) (space.Box, error) { return a.box, nil }
func (a arrayCell) Frame() space.Frame                        { return space.Frame{Horizontal: space.WGS84} }
func (a arrayCell) Fill(_ context.Context, w space.Window, dst []float64, valid []bool) error {
	x, y, err := w.Zone.CRS().Forward(a.box.West, a.box.South)
	if err != nil {
		return err
	}
	l := w.Layout()
	r, c, ok := l.CellOf(x, y)
	if !ok || r < w.Row || r >= w.Row+w.Rows || c < w.Col || c >= w.Col+w.Cols {
		return nil
	}
	i := (r-w.Row)*w.Cols + (c - w.Col)
	dst[i], valid[i] = a.v, true
	return nil
}

// The conflict rules behind the design, on this repository's own layout.
func TestConflictRules(t *testing.T) {
	cell := func(row uint64) func(s *icechunk.Session) {
		return func(s *icechunk.Session) {
			a, err := icezarr.OpenArray(ctx, s, arrayPath(33, "surface", space.M25, "surface"), nil)
			if err != nil {
				t.Fatal(err)
			}
			nd, _ := zarr.FromSlice([]uint64{1, 1}, []int32{1})
			if err := a.Write(ctx, []uint64{row, 0}, nd); err != nil {
				t.Fatal(err)
			}
		}
	}
	overview := func(s *icechunk.Session) {
		a, err := icezarr.OpenArray(ctx, s, arrayPath(33, "surface", space.KM1, "surface"), nil)
		if err != nil {
			t.Fatal(err)
		}
		nd, _ := zarr.FromSlice([]uint64{1, 1}, []int32{1})
		if err := a.Write(ctx, []uint64{0, 0}, nd); err != nil {
			t.Fatal(err)
		}
	}
	attrs := func(path string) func(s *icechunk.Session) {
		return func(s *icechunk.Session) {
			if err := s.SetMetadata(ctx, path, []byte(`{"zarr_format":3,"node_type":"group","attributes":{"a":1}}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	both := func(fs ...func(s *icechunk.Session)) func(s *icechunk.Session) {
		return func(s *icechunk.Session) {
			for _, f := range fs {
				f(s)
			}
		}
	}
	for _, c := range []struct {
		name     string
		a, b     func(s *icechunk.Session)
		conflict bool
	}{
		{"different chunks of one array", cell(0), cell(5000), false},
		{"the same chunk, different cells", cell(0), cell(1), true},
		{"far apart, sharing an overview chunk", both(cell(0), overview), both(cell(5000), overview), true},
		{"far apart, overviews left for later", cell(0), cell(5000), false},
		{"group attributes against chunks under the group", attrs("/33/surface"), cell(0), false},
		{"two edits of one group's attributes", attrs("/33/surface"), attrs("/33/surface"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := newDB(t)
			if err := db.CreateLayer(ctx, elevation); err != nil {
				t.Fatal(err)
			}
			sa, err := db.repo.WritableSession(ctx, "main")
			if err != nil {
				t.Fatal(err)
			}
			sb, err := db.repo.WritableSession(ctx, "main")
			if err != nil {
				t.Fatal(err)
			}
			c.a(sa)
			c.b(sb)
			if _, err := sa.Commit(ctx, "a", &icechunk.CommitOptions{Rebase: true}); err != nil {
				t.Fatal(err)
			}
			_, err = sb.Commit(ctx, "b", &icechunk.CommitOptions{Rebase: true})
			if got := errors.Is(err, icechunk.ErrConflict); got != c.conflict {
				t.Errorf("conflict %v, want %v: %v", got, c.conflict, err)
			}
		})
	}
}

// Writers on one chunk all land: a conflict re-runs the update from the new tip.
func TestUpdateExpectedSnapshot(t *testing.T) {
	ctx := t.Context()
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	before, err := db.Repository().LookupBranch(ctx, db.Branch)
	if err != nil {
		t.Fatal(err)
	}
	cell := space.Box{West: 15, South: 47, East: 15, North: 47}
	other := space.Box{West: 15, South: 48, East: 15, North: 48}
	first, err := db.Update(ctx, &UpdateOptions{Job: "first", ExpectedSnapshot: before},
		Patch{Layer: elevation.Name, Source: arrayCell{cell, 1}})
	if err != nil {
		t.Fatal(err)
	}
	again, err := db.Update(ctx, &UpdateOptions{Job: "first", ExpectedSnapshot: before})
	if err != nil || !again.AlreadyApplied || again.Snapshot != first.Snapshot {
		t.Fatalf("retried job returned %+v, %v", again, err)
	}

	assertConflict := func(err error, expected, actual icechunk.SnapshotID) {
		t.Helper()
		conflict, ok := errors.AsType[*icechunk.ConflictError](err)
		if !ok || !errors.Is(err, icechunk.ErrConflict) || conflict.Expected != expected || conflict.Actual != actual {
			t.Fatalf("expected conflict from tip %s to %s, got %v", expected, actual, err)
		}
	}
	_, err = db.Update(ctx, &UpdateOptions{ExpectedSnapshot: before},
		Patch{Layer: elevation.Name, Source: source.Func{Box: cell, At: func(float64, float64) (float64, bool) {
			t.Fatal("a stale update sampled its source")
			return 0, false
		}}})
	assertConflict(err, before, first.Snapshot)

	// Move the tip on a different chunk while the expected-tip update samples.
	// A normal Update could rebase across this write.
	var concurrent *Result
	var once sync.Once
	_, err = db.Update(ctx, &UpdateOptions{ExpectedSnapshot: first.Snapshot},
		Patch{Layer: elevation.Name, Source: source.Func{
			Box: space.Box{West: 14.999, South: 46.999, East: 15.001, North: 47.001},
			At: func(float64, float64) (float64, bool) {
				once.Do(func() {
					var err error
					concurrent, err = db.Update(ctx, nil, Patch{Layer: elevation.Name, Source: arrayCell{other, 2}})
					if err != nil {
						t.Fatal(err)
					}
				})
				return 3, true
			},
		}})
	if concurrent == nil {
		t.Fatal("the update never sampled its source")
	}
	assertConflict(err, first.Snapshot, concurrent.Snapshot)
	tip, err := db.Repository().LookupBranch(ctx, db.Branch)
	if err != nil || tip != concurrent.Snapshot {
		t.Fatalf("branch tip = %s, %v, want %s", tip, err, concurrent.Snapshot)
	}
}

func TestConcurrentUpdatesLoseNothing(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	var cells []space.Box
	for i := range 8 {
		lon := 15 + float64(i)*0.002 // all in one 25 km chunk
		cells = append(cells, space.Box{West: lon, South: 47.1, East: lon, North: 47.1})
	}
	var wg sync.WaitGroup
	errs := make([]error, len(cells))
	for i, c := range cells {
		wg.Go(func() {
			_, errs[i] = db.Update(ctx, nil, Patch{Layer: "surface", Source: arrayCell{c, float64(i + 1)}})
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	l := space.Layout{Zone: 33, Level: space.M25}
	for i, c := range cells {
		x, y, _ := space.Zone(33).CRS().Forward(c.West, c.South)
		row, col, _ := l.CellOf(x, y)
		p, err := r.ReadWindow(ctx, "surface", space.Window{Zone: 33, Level: space.M25, Row: row, Col: col, Rows: 1, Cols: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if v := p.Float64s()[0]; v != float64(i+1) {
			t.Errorf("cell %d: %g", i, v)
		}
	}
}

func TestMergeAndErase(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 15, South: 47, East: 15.01, North: 47.01}
	constant := func(v float64) source.Func {
		return source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return v, true }}
	}
	read := func() []float64 {
		r, err := db.Reader(ctx, icechunk.AtBranch("main"))
		if err != nil {
			t.Fatal(err)
		}
		ps, err := r.Read(ctx, "surface", box, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ps[0].Float64s()
	}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: constant(10)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: constant(4), Merge: func(old, new float64) float64 { return max(old, new) }}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range read() {
		if !math.IsNaN(v) {
			found = true
			if v != 10 {
				t.Fatalf("max merge: %g", v)
			}
		}
	}
	if !found {
		t.Fatal("nothing written")
	}
	// A source without an answer leaves cells alone.
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return 0, false }}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: constant(math.NaN())}); err != nil {
		t.Fatal(err)
	}
	for _, v := range read() {
		if !math.IsNaN(v) {
			t.Fatalf("after erasing: %g", v)
		}
	}
	// With every cell erased, the chunk is gone.
	s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, err := range s.ChunkRefs(ctx, arrayPath(33, "surface", space.M25, "surface")) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 0 {
		t.Errorf("%d chunks left", n)
	}
}

// Erasing where nothing is stored isn't an error, and commits nothing.
func TestEraseNothing(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	before := commits(t, db)
	erase := source.Func{Box: space.Box{West: 15, South: 47, East: 15.01, North: 47.01}, At: func(lon, lat float64) (float64, bool) { return math.NaN(), true }}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: erase}); err != nil {
		t.Fatal(err)
	}
	if got := commits(t, db); got != before && got != before+1 {
		t.Errorf("%d commits", got-before)
	}
}

func TestJobRunsOnce(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	src := source.Func{Box: space.Box{West: 15, South: 47, East: 15.01, North: 47.01}, At: func(lon, lat float64) (float64, bool) { return 3, true }}
	add := func(old, new float64) float64 {
		if math.IsNaN(old) {
			return new
		}
		return old + new
	}
	first, err := db.Update(ctx, &UpdateOptions{Job: "job-1"}, Patch{Layer: "surface", Source: src, Merge: add})
	if err != nil {
		t.Fatal(err)
	}
	before := commits(t, db)
	again, err := db.Update(ctx, &UpdateOptions{Job: "job-1"}, Patch{Layer: "surface", Source: src, Merge: add})
	if err != nil {
		t.Fatal(err)
	}
	if !again.AlreadyApplied || again.Snapshot != first.Snapshot || commits(t, db) != before {
		t.Errorf("second run: %+v, first %v", again, first.Snapshot)
	}
}

// hookSource runs hook the first time it is asked for cells.
type hookSource struct {
	source.Func
	once sync.Once
	hook func()
}

func (h *hookSource) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	h.once.Do(h.hook)
	return h.Func.Fill(ctx, w, dst, valid)
}

// Two deliveries of one job that overlap: the second must find the first's
// commit wherever it lands, and not add again (#79).
func TestJobDeliveriesOverlap(t *testing.T) {
	box := space.Box{West: 15, South: 47, East: 15.01, North: 47.01}
	three := source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return 3, true }}
	add := func(old, new float64) float64 {
		if math.IsNaN(old) {
			return new
		}
		return old + new
	}
	deliver := func(db *DB, src Source) (*Result, error) {
		return db.Update(ctx, &UpdateOptions{Job: "job-1"}, Patch{Layer: "surface", Source: src, Merge: add})
	}
	// check requires that the late delivery reports the first's commit, that
	// one commit carries the job, and that every cell holds 3, added once.
	check := func(t *testing.T, db *DB, late, first *Result) {
		t.Helper()
		if !late.AlreadyApplied || late.Snapshot != first.Snapshot || len(late.Chunks) != 0 {
			t.Errorf("late delivery returned %+v, want AlreadyApplied with snapshot %s", late, first.Snapshot)
		}
		n := 0
		for si, err := range db.repo.Ancestry(ctx, icechunk.AtBranch(db.Branch)) {
			if err != nil {
				t.Fatal(err)
			}
			if si.Metadata[jobKey] == "job-1" {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d commits carry job-1, want 1", n)
		}
		r, err := db.Reader(ctx, icechunk.AtBranch(db.Branch))
		if err != nil {
			t.Fatal(err)
		}
		ps, err := r.Read(ctx, "surface", box, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		cells := 0
		for _, p := range ps {
			for _, v := range p.Float64s() {
				if math.IsNaN(v) {
					continue
				}
				if cells++; v != 3 {
					t.Fatalf("a cell holds %g, want 3", v)
				}
			}
		}
		if cells == 0 {
			t.Fatal("no cell holds the job's value")
		}
	}

	// The first delivery commits while the second samples, so the second's
	// commit conflicts and it runs again from the new tip.
	t.Run("commit while sampling", func(t *testing.T) {
		db := newDB(t)
		if err := db.CreateLayer(ctx, elevation); err != nil {
			t.Fatal(err)
		}
		var first *Result
		slow := &hookSource{Func: three, hook: func() {
			var err error
			if first, err = deliver(db, three); err != nil || first.AlreadyApplied {
				t.Errorf("first delivery: %+v, %v", first, err)
			}
		}}
		late, err := deliver(db, slow)
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			t.Fatal("the late delivery never sampled its source")
		}
		check(t, db, late, first)
	})

	// Another consumer's cached branch tip predates the first delivery's
	// commit, which its writable session then starts from.
	t.Run("stale consumer", func(t *testing.T) {
		st := storage.NewMemory(nil)
		db, err := Create(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.CreateLayer(ctx, elevation); err != nil {
			t.Fatal(err)
		}
		other, err := Open(ctx, st, &icechunk.Options{RepoInfoTTL: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		first, err := deliver(db, three)
		if err != nil || first.AlreadyApplied {
			t.Fatalf("first delivery: %+v, %v", first, err)
		}
		late, err := deliver(other, three)
		if err != nil {
			t.Fatal(err)
		}
		check(t, db, late, first)
	})
}

func TestFrames(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, Layer{Name: "dem", DataType: "float32", Native: space.M25, VerticalDatum: "EGM2008"}); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 15, South: 47, East: 15.01, North: 47.01}
	wgs := source.Func{Box: box, At: always, Vertical: "EGM2008"}
	if _, err := db.Update(ctx, nil, Patch{Layer: "dem", Source: wgs}); err != nil {
		t.Errorf("the layer's own frame: %v", err)
	}
	wrongDatum := source.Func{Box: box, At: always, Vertical: "NAVD88"}
	if _, err := db.Update(ctx, nil, Patch{Layer: "dem", Source: wrongDatum}); !errors.Is(err, ErrFrame) {
		t.Errorf("another vertical datum: %v", err)
	}
	nad83, err := geozarr.CRSFromCode("EPSG:26910") // NAD83 / UTM zone 10N
	if err != nil {
		t.Fatal(err)
	}
	vals, _ := zarr.FromSlice([]uint64{2, 2}, []float32{1, 2, 3, 4})
	arr := &source.Array{Values: vals, CRS: nad83, Transform: geozarr.Affine{25, 0, 500000, 0, -25, 5000000}}
	if _, err := db.Update(ctx, nil, Patch{Layer: "dem", Source: arr}); !errors.Is(err, ErrFrame) {
		t.Errorf("NAD83 in UTM: %v", err)
	}
	res, err := db.Update(ctx, nil, Patch{Layer: "dem", Source: arr, AssumeFrame: "pre-transformed with PDAL"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for si, err := range db.repo.Ancestry(ctx, icechunk.AtBranch("main")) {
		if err != nil {
			t.Fatal(err)
		}
		if si.ID == res.Snapshot {
			got, ok := si.Metadata[assumedKey].([]any)
			found = ok && len(got) == 1 && got[0] == "pre-transformed with PDAL"
			if !found {
				t.Errorf("metadata: %v", si.Metadata)
			}
		}
	}
	if !found {
		t.Error("the commit doesn't record the reason")
	}
}

var _ Shifter = (*source.Raster)(nil)

// nadRaster returns a raster of 1000 m heights in NAD83(2011) / UTM zone 11N,
// 300 m across, at Lake Tahoe.
func nadRaster(t *testing.T, crs *geozarr.CRS, opts *source.RasterOptions) *source.Raster {
	t.Helper()
	const n, cell, x0, y1 = 10, 30.0, 240_000.0, 4_321_000.0
	xs, ys, vals := make([]float64, n), make([]float64, n), make([]float32, n*n)
	for i := range n {
		xs[i], ys[i] = x0+(float64(i)+0.5)*cell, y1-(float64(i)+0.5)*cell
	}
	for i := range vals {
		vals[i] = 1000
	}
	xa, _ := zarr.FromSlice([]uint64{n}, xs)
	ya, _ := zarr.FromSlice([]uint64{n}, ys)
	va, _ := zarr.FromSlice([]uint64{n, n}, vals)
	spec := &geozarr.DatasetSpec{Variables: []*geozarr.VariableSpec{
		{Name: "x", Dims: []string{"x"}, Data: &geozarr.Data{Values: xa}},
		{Name: "y", Dims: []string{"y"}, Data: &geozarr.Data{Values: ya}},
		{Name: "dem", Dims: []string{"y", "x"}, Data: &geozarr.Data{Values: va}},
	}}
	store := zarr.NewMemoryStore()
	if err := geozarr.Write(ctx, store, "", spec, nil); err != nil {
		t.Fatal(err)
	}
	ds, err := geozarr.Open(ctx, geozarr.StoreSource(store), "")
	if err != nil {
		t.Fatal(err)
	}
	o := source.RasterOptions{}
	if opts != nil {
		o = *opts
	}
	o.CRS = crs
	r, err := source.NewRaster(ctx, ds, "dem", &o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestShiftedFrames(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, Layer{Name: "dem", DataType: "float32", Native: space.M10, VerticalDatum: "EGM2008", Zones: []space.Zone{10, 11}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, Layer{Name: "cover", DataType: "float32", Native: space.M10, Zones: []space.Zone{10, 11}}); err != nil {
		t.Fatal(err)
	}
	nad, err := geozarr.ParseProjString("+proj=utm +zone=11 +ellps=GRS80")
	if err != nil {
		t.Fatal(err)
	}
	nad.Datum = "NAD83 (National Spatial Reference System 2011)"

	// Positions alone, for a layer without heights, with the epoch recorded.
	plain := nadRaster(t, nad, &source.RasterOptions{Frame: &space.Frame{Epoch: 2010}})
	res, err := db.Update(ctx, nil, Patch{Layer: "cover", Source: plain})
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks[11] == 0 {
		t.Errorf("chunks %v", res.Chunks)
	}
	var md map[string]any
	for si, err := range db.repo.Ancestry(ctx, icechunk.AtBranch(db.Branch)) {
		if err != nil {
			t.Fatal(err)
		}
		if si.ID == res.Snapshot {
			md = si.Metadata
		}
	}
	want := `[{"datum":"NAD83 (National Spatial Reference System 2011)","epoch":2010}]`
	if got, _ := json.Marshal(md[frameKey]); string(got) != want {
		t.Errorf("metadata %s, want %s", got, want)
	}

	// The shifted raster's bounds hold its corners, shifted 1.5 m west.
	shifted, err := plain.Shift("")
	if err != nil {
		t.Fatal(err)
	}
	box, err := shifted.Bounds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := source.NewShift(nad, plain.Frame(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, xy := range [][2]float64{{240_000, 4_321_000}, {240_300, 4_320_700}} {
		lon, lat, _ := nad.Inverse(xy[0], xy[1])
		glon, glat, _, err := sh.Forward(lon, lat, 0)
		if err != nil {
			t.Fatal(err)
		}
		if d := (lon - glon) * 111_320 * math.Cos(lat*math.Pi/180); d < 1.3 || d > 1.6 {
			t.Errorf("shifted %.3f m west", d)
		}
		if glon < box.West || glon > box.East || glat < box.South || glat > box.North {
			t.Errorf("(%v, %v) is outside %+v", glon, glat, box)
		}
	}

	// NAVD88 heights need geoids to reach EGM2008.
	heights := &source.RasterOptions{Frame: &space.Frame{Vertical: "NAVD88"}}
	if _, err := db.Update(ctx, nil, Patch{Layer: "dem", Source: nadRaster(t, nad, heights)}); !errors.Is(err, ErrFrame) || !errors.Is(err, geozarr.ErrUnsupported) {
		t.Errorf("without geoids: %v", err)
	}
	constant := func(n float32) *geozarr.VerticalShift {
		g, err := geozarr.NewVerticalGrid(-121, 38, 1, 1, 2, 2, []float32{n, n, n, n})
		if err != nil {
			t.Fatal(err)
		}
		return &geozarr.VerticalShift{Grids: []*geozarr.VerticalGrid{g}, Multiplier: 1}
	}
	geo, err := geozarr.ParseProjString("+proj=longlat +ellps=GRS80")
	if err != nil {
		t.Fatal(err)
	}
	geo.Datum = nad.Datum
	heights.Geoids = []source.Geoid{{Vertical: "NAVD88", CRS: geo, N: constant(-30)}, {Vertical: "EGM2008", N: constant(-28)}}
	res, err = db.Update(ctx, nil, Patch{Layer: "dem", Source: nadRaster(t, nad, heights)})
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch(db.Branch))
	if err != nil {
		t.Fatal(err)
	}
	ps, err := r.Read(ctx, "dem", space.Box{West: -120.0015, South: 38.998, East: -120.0005, North: 38.999}, 0, nil)
	if err != nil || len(ps) == 0 {
		t.Fatal(ps, err)
	}
	// 1000 m above NAVD88 is 970 m above NAD83(2011)'s ellipsoid, about 969 m
	// above G2296's, and 997 m above EGM2008 here.
	for _, p := range ps {
		for _, v := range p.Float64s() {
			if !(v > 996.5 && v < 997.5) {
				t.Fatalf("zone %s: heights %v", p.Window.Zone, p.Float64s())
			}
		}
	}

	// geozarr-go has no shift from NAD83's first realization.
	nad1986, err := geozarr.CRSFromCode("EPSG:26911")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Update(ctx, nil, Patch{Layer: "cover", Source: nadRaster(t, nad1986, nil)}); !errors.Is(err, ErrFrame) {
		t.Errorf("NAD83 (1986): %v", err)
	}
}

func TestMetadataLimit(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	big := map[string]any{"ingest_plan": strings.Repeat("x", 5000)}
	src := source.Func{Box: space.Box{West: 15, South: 47, East: 15.01, North: 47.01}, At: always}
	if _, err := db.Update(ctx, &UpdateOptions{Metadata: big}, Patch{Layer: "surface", Source: src}); !errors.Is(err, ErrMetadata) {
		t.Errorf("%v", err)
	}
}

func TestZoneList(t *testing.T) {
	db := newDB(t)
	l := elevation
	l.Zones = []space.Zone{33}
	if err := db.CreateLayer(ctx, l); err != nil {
		t.Fatal(err)
	}
	inside := source.Func{Box: space.Box{West: 15, South: 47, East: 15.01, North: 47.01}, At: always}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: inside}); err != nil {
		t.Error(err)
	}
	// By the zone edge the overlap belongs to zone 32 too, which the layer doesn't list.
	edge := source.Func{Box: space.Box{West: 12.001, South: 47, East: 12.002, North: 47.001}, At: always}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: edge}); !errors.Is(err, ErrZone) {
		t.Errorf("by the zone edge: %v", err)
	}
}

// An empty, non-nil zone list is refused, when a layer is created and when one
// is read. Only a nil list means every zone.
func TestEmptyZoneList(t *testing.T) {
	db := newDB(t)
	before := commits(t, db)
	l := Layer{Name: "none", DataType: "float32", Native: space.KM1, Zones: []space.Zone{}}
	if err := db.CreateLayer(ctx, l); !errors.Is(err, ErrInvalidLayer) {
		t.Fatalf("CreateLayer with Zones: []space.Zone{}: %v, want ErrInvalidLayer", err)
	}
	if got := commits(t, db); got != before {
		t.Errorf("the refused layer made %d commits", got-before)
	}
	// The name is still free.
	l.Zones = []space.Zone{33}
	if err := db.CreateLayer(ctx, l); err != nil {
		t.Fatal(err)
	}
	inside := source.Func{Box: space.Box{West: 15, South: 47, East: 15.01, North: 47.01}, At: always}
	if res, err := db.Update(ctx, nil, Patch{Layer: "none", Source: inside}); err != nil || res.Chunks[33] != 1 {
		t.Errorf("update in zone 33: %+v, %v", res, err)
	}

	// Another writer's layer that lists no zones doesn't load as every zone.
	s, err := db.repo.WritableSession(ctx, db.Branch)
	if err != nil {
		t.Fatal(err)
	}
	for name, zones := range map[string]any{"empty": []any{}, "all": nil} {
		info := map[string]any{"name": name, "native": "1km", "spatial_chunk": 1000,
			"variables": []any{map[string]any{"name": name, "data_type": "float32", "aggregate": "mean"}}}
		if zones != nil {
			info["zones"] = zones
		}
		if err := s.CreateGroup(ctx, "/layers/"+name, map[string]any{layerAttr: info}); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := loadLayer(s, "empty"); err == nil {
		t.Errorf("a stored layer with zones [] loads with %d zones", len(got.zones))
	}
	if got, err := loadLayer(s, "all"); err != nil || len(got.zones) != 62 {
		t.Errorf("a stored layer without zones: %+v, %v; want every zone", got, err)
	}
}

func TestDuplicateLayerDimensionsAndZones(t *testing.T) {
	for _, tc := range []struct {
		name  string
		zones []space.Zone
		dims  []Dim
	}{
		{"zones", []space.Zone{33, 33}, nil},
		{"dimensions", []space.Zone{33}, []Dim{{Name: "time", Size: 2}, {Name: "time", Size: 3}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newDB(t)
			before := commits(t, db)
			l := Layer{Name: "duplicate", DataType: "float32", Native: space.KM1, Zones: tc.zones, Dims: tc.dims}
			if err := db.CreateLayer(ctx, l); !errors.Is(err, ErrInvalidLayer) {
				t.Fatalf("CreateLayer: %v, want ErrInvalidLayer", err)
			}
			if got := commits(t, db); got != before {
				t.Errorf("the refused layer made %d commits", got-before)
			}
			// The same malformed metadata can already exist in a repository.
			s, err := db.repo.WritableSession(ctx, db.Branch)
			if err != nil {
				t.Fatal(err)
			}
			info := map[string]any{
				"name": l.Name, "native": "1km", "spatial_chunk": 1000,
				"variables": []any{map[string]any{"name": l.Name, "data_type": "float32", "aggregate": "mean"}},
				"dims":      tc.dims,
			}
			var zoneIDs []string
			for _, z := range tc.zones {
				zoneIDs = append(zoneIDs, z.String())
			}
			info["zones"] = zoneIDs
			if err := s.CreateGroup(ctx, "/layers/"+l.Name, map[string]any{layerAttr: info}); err != nil {
				t.Fatal(err)
			}
			if _, err := loadLayer(s, l.Name); !errors.Is(err, ErrInvalidLayer) {
				t.Errorf("loadLayer: %v, want ErrInvalidLayer", err)
			}
		})
	}
}

// A layer over time: a patch fills one time step and leaves the others alone.
func TestLeadingDimension(t *testing.T) {
	for _, chunk := range []uint64{1, 2} {
		db := newDB(t)
		if err := db.CreateLayer(ctx, Layer{
			Name: "agb", DataType: "int16", Fill: int16(-9999), ScaleFactor: 0.1, Native: space.M100, SpatialChunk: 250,
			Dims: []Dim{{Name: "time", Size: 4, Chunk: chunk}},
		}); err != nil {
			t.Fatal(err)
		}
		box := space.Box{West: 15, South: 47, East: 15.02, North: 47.02}
		for _, tm := range []uint64{1, 3} {
			v := float64(tm) * 10
			src := source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return v, true }}
			if _, err := db.Update(ctx, nil, Patch{Layer: "agb", At: []uint64{tm}, Source: src}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Update(ctx, nil, Patch{Layer: "agb", Source: source.Func{Box: box, At: always}}); !errors.Is(err, ErrNoLayer) {
			t.Errorf("no time index: %v", err)
		}
		if _, err := db.Update(ctx, nil, Patch{Layer: "agb", At: []uint64{4}, Source: source.Func{Box: box, At: always}}); !errors.Is(err, ErrNoLayer) {
			t.Errorf("past the end: %v", err)
		}
		r, err := db.Reader(ctx, icechunk.AtBranch("main"))
		if err != nil {
			t.Fatal(err)
		}
		for tm, want := range []float64{math.NaN(), 10, math.NaN(), 30} {
			ps, err := r.Read(ctx, "agb", box, 0, &ReadOptions{At: []uint64{uint64(tm)}})
			if err != nil {
				t.Fatal(err)
			}
			if len(ps) != 1 {
				t.Fatalf("%d pieces", len(ps))
			}
			seen := false
			for _, v := range ps[0].Float64s() {
				if math.IsNaN(want) && !math.IsNaN(v) {
					t.Fatalf("chunk %d time %d: %g", chunk, tm, v)
				}
				if !math.IsNaN(want) && !math.IsNaN(v) {
					seen = true
					if v != want {
						t.Fatalf("chunk %d time %d: %g, want %g", chunk, tm, v, want)
					}
				}
			}
			if !math.IsNaN(want) && !seen {
				t.Errorf("chunk %d time %d: no values", chunk, tm)
			}
		}
	}
}

func TestExtraVariable(t *testing.T) {
	db := newDB(t)
	l := elevation
	l.Extra = []Variable{{Name: "count", DataType: "uint8", Fill: uint8(0), Aggregate: Sum}}
	if err := db.CreateLayer(ctx, l); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 15, South: 47, East: 15.01, North: 47.01}
	res, err := db.Update(ctx, &UpdateOptions{Message: "a DEM and its counts"},
		Patch{Layer: "surface", Source: source.Func{Box: box, At: always}},
		Patch{Layer: "surface", Variable: "count", Source: source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return 3, true }}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks[33] != 2 {
		t.Errorf("chunks %v", res.Chunks)
	}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Variable: "count", Source: source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return 300, true }}}); !errors.Is(err, ErrRange) {
		t.Errorf("300 in a uint8: %v", err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	ps, err := r.Read(ctx, "surface", box, 0, &ReadOptions{Variable: "count"})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, v := range ps[0].Float64s() {
		if v == 3 {
			n++
		}
	}
	if n == 0 {
		t.Error("no counts")
	}
}

func TestRead(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	wide := space.Box{West: 11.8, South: 59.97, East: 12.2, North: 60.03}
	if _, err := db.Update(ctx, &UpdateOptions{Concurrency: 4}, Patch{Layer: "surface", Source: source.Func{Box: wide, At: always}}); err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	// Up to 10 km, across the edge: one piece, from one zone.
	dlon := 9000 / space.ParallelRadius(60) * 180 / math.Pi
	small := space.Box{West: 12 - dlon/2, South: 59.98, East: 12 + dlon/2, North: 60.02}
	ps, err := r.Read(ctx, "surface", small, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 {
		t.Errorf("%d pieces for a box under 10 km", len(ps))
	}
	checkPieces(t, ps)
	// Wider: one piece per zone, with no gap between them.
	ps, err = r.Read(ctx, "surface", wide, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].Window.Zone != 32 || ps[1].Window.Zone != 33 {
		t.Errorf("pieces %v", ps)
	}
	checkPieces(t, ps)
	// Bad requests.
	if _, err := r.Read(ctx, "nothing", small, 0, nil); !errors.Is(err, ErrNoLayer) {
		t.Errorf("no layer: %v", err)
	}
	if _, err := r.Read(ctx, "surface", small, space.M10, nil); !errors.Is(err, ErrNoLayer) {
		t.Errorf("a level finer than native: %v", err)
	}
	if _, err := r.Read(ctx, "surface", small, 0, &ReadOptions{MaxCells: 10}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over the limit: %v", err)
	}
}

// A point on a cell edge is in the cell CellOf names: an Update of a point
// source writes that cell, and a Read of the point returns it (#80).
func TestPointOnCellEdgeReadAndUpdate(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	five := func(lon, lat float64) (float64, bool) { return 5, true }
	for _, c := range []struct {
		name     string
		lon, lat float64
		zone     space.Zone
		row, col uint64
	}{
		{"off any edge", 14.9, 47.1, 33, 167348, 15696},
		{"zone 32 central meridian", 9, 47.1, 32, 167348, 16000},
		{"equator", 14.9, 0, 33, 376000, 15554},
		{"north pole", 0, 90, space.UPSNorth, 80000, 80000},
	} {
		// The neighbourhood first, so the cell holds data even if the point's
		// own Update writes nothing.
		around := space.Box{West: c.lon - 0.001, South: max(c.lat-0.001, -90), East: c.lon + 0.001, North: min(c.lat+0.001, 90)}
		if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: source.Func{Box: around, At: five}}); err != nil {
			t.Fatal(err)
		}
		pt := space.Box{West: c.lon, South: c.lat, East: c.lon, North: c.lat}
		res, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: arrayCell{pt, 7}})
		if err != nil {
			t.Fatal(err)
		}
		if res.Snapshot == (icechunk.SnapshotID{}) || len(res.Chunks) != 1 || res.Chunks[c.zone] != 1 {
			t.Errorf("%s: the point's Update wrote %v, want one chunk of zone %s", c.name, res.Chunks, c.zone)
		}
		r, err := db.Reader(ctx, icechunk.AtBranch(db.Branch))
		if err != nil {
			t.Fatal(err)
		}
		ps, err := r.Read(ctx, "surface", pt, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := space.Window{Zone: c.zone, Level: space.M25, Row: c.row, Col: c.col, Rows: 1, Cols: 1}
		if len(ps) != 1 || ps[0].Window != want {
			t.Errorf("%s: Read of the point returned %d pieces, want one of %+v", c.name, len(ps), want)
			continue
		}
		if v := ps[0].Float64s()[0]; v != 7 {
			t.Errorf("%s: the point reads %g, want 7", c.name, v)
		}
	}
}

func checkPieces(t *testing.T, ps []*Piece) {
	t.Helper()
	for _, p := range ps {
		vals := p.Float64s()
		g := p.Window.Grid()
		n := 0
		for row := range g.Rows {
			for col := range g.Cols {
				v := vals[row*g.Cols+col]
				if math.IsNaN(v) {
					continue
				}
				n++
				x, y := g.Centre(row, col)
				lon, lat, err := g.CRS.Inverse(x, y)
				if err != nil {
					t.Fatal(err)
				}
				if math.Abs(v-surface(lon, lat)) > 0.0051 {
					t.Fatalf("zone %s at %g, %g: %g, want %g", p.Window.Zone, lon, lat, v, surface(lon, lat))
				}
			}
		}
		if n == 0 {
			t.Errorf("zone %s piece holds no values", p.Window.Zone)
		}
	}
}

// A target grid across a zone edge has no seam: no holes, and values within
// what bilinear interpolation of this surface allows.
func TestMosaic(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 11.9, South: 59.95, East: 12.1, North: 60.05}
	if _, err := db.Update(ctx, &UpdateOptions{Concurrency: 4}, Patch{Layer: "surface", Source: source.Func{Box: box, At: always}}); err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	x, y, err := space.Zone(32).CRS().Forward(12, 60)
	if err != nil {
		t.Fatal(err)
	}
	const size = 200
	for _, target := range []space.Grid{
		{CRS: space.Zone(32).CRS(), Transform: geozarr.Affine{50, 0, x - size*25, 0, -50, y + size*25}, Rows: size, Cols: size},
		{CRS: space.LonLatCRS(), Transform: geozarr.Affine{0.0008, 0, 11.92, 0, -0.0004, 60.04}, Rows: size, Cols: size},
	} {
		vals, err := r.Mosaic(ctx, "surface", target, &MosaicOptions{Level: space.M25})
		if err != nil {
			t.Fatal(err)
		}
		worst := 0.0
		for row := range target.Rows {
			for col := range target.Cols {
				tx, ty := target.Centre(row, col)
				lon, lat, err := target.CRS.Inverse(tx, ty)
				if err != nil {
					t.Fatal(err)
				}
				v := vals[row*target.Cols+col]
				if math.IsNaN(v) {
					t.Fatalf("a hole at %g, %g", lon, lat)
				}
				worst = max(worst, math.Abs(v-surface(lon, lat)))
			}
		}
		t.Logf("worst %g m", worst)
		if worst > 0.02 {
			t.Errorf("worst difference %g m", worst)
		}
	}
}

// A mosaic reads the coarsest level no larger than the target's cells, whatever
// the CRS's units and its scale at the target.
func TestMosaicLevel(t *testing.T) {
	crs := func(s string) *geozarr.CRS {
		parse := geozarr.CRSFromCode
		if strings.HasPrefix(s, "+") {
			parse = geozarr.ParseProjString
		}
		c, err := parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	around := func(code string, lon, lat, cell float64) space.Grid { // 100 × 100 cells
		c := crs(code)
		x, y, err := c.Forward(lon, lat)
		if err != nil {
			t.Fatal(err)
		}
		return space.Grid{CRS: c, Transform: geozarr.Affine{cell, 0, x - 50*cell, 0, -cell, y + 50*cell}, Rows: 100, Cols: 100}
	}
	const rotated = "+proj=ob_tran +o_proj=longlat +o_lat_p=39.25 +o_lon_p=0 +lon_0=18 +a=6378137 +rf=298.257223563"
	for _, c := range []struct {
		name     string
		target   space.Grid
		want, up space.Level // the level, and how far it may go up for a smaller read
	}{
		{"New York, 100 US feet", around("EPSG:2263", -74, 40.7, 100), space.M10, space.M10},
		{"Oslo, 100 units of Web Mercator", around("EPSG:3857", 10.75, 59.9, 100), space.M50, space.M100},
		{"Oslo, 0.001°", around("EPSG:4326", 10.75, 59.9, 0.001), space.M50, space.M100},
		{"Europe on a rotated pole, 0.11°", space.Grid{CRS: crs(rotated), Transform: geozarr.Affine{0.11, 0, -5, 0, -0.11, 5}, Rows: 90, Cols: 90}, space.KM1, space.KM1},
		{"a zone's own cells", around("EPSG:32632", 9, 45, 100), space.M100, space.M100},
		{"its cells where they are 99.4 m wide", around("EPSG:32632", 18, 45, 100), space.M100, space.M100},
		{"its cells south of the equator", around("EPSG:32733", 15, -30, 100), space.M100, space.M100},
		{"a little less than a level", around("EPSG:32632", 9, 45, 99.9), space.M50, space.M50},
		{"97 units that are 100.01 m at the pole", around("EPSG:3413", 0, 90, 97), space.M50, space.M50},
		{"a European grid at Lisbon", around("EPSG:3035", -9.1, 38.7, 100), space.M100, space.M100},
		{"cells of 100 × 25 m", space.Grid{CRS: crs("EPSG:32632"), Transform: geozarr.Affine{100, 0, 500_000, 0, -25, 5_000_000}, Rows: 100, Cols: 100}, space.M10, space.M100},
		{"the world, 1°", space.Grid{CRS: space.LonLatCRS(), Transform: geozarr.Affine{1, 0, -180, 0, -1, 90}, Rows: 180, Cols: 360}, space.KM1, space.KM1},
		{"bands around the world", space.Grid{CRS: space.LonLatCRS(), Transform: geozarr.Affine{360, 0, -180, 0, -1, 90}, Rows: 180, Cols: 1}, space.KM1, space.KM1},
		{"a middle beside the globe", space.Grid{CRS: crs("+proj=laea +lat_0=0 +datum=WGS84"), Transform: geozarr.Affine{100_000, 0, 0, 0, -100_000, 0}, Rows: 254, Cols: 254}, space.KM1, space.KM1},
	} {
		l := &layerInfo{native: space.M10}
		if got, up := levelFor(l, c.target), l.levelWithin(unitCell(c.target)); got != c.want || up != c.up {
			t.Errorf("%s: %s, up to %s, want %s, up to %s", c.name, got, up, c.want, c.up)
		}
	}
}

// Near a pole a cell of longitude and latitude is a sliver. The level that fits
// its width can have more cells than one read holds, and the next one is read.
func TestMosaicLevelTooLarge(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, Layer{Name: "surface", DataType: "float32", Native: space.M1, Zones: []space.Zone{space.UPSNorth}}); err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: -0.01, South: 84.999, East: 0.01, North: 85.001}
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: source.Func{Box: box, At: always}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RebuildOverviews(ctx, "surface", nil); err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	// Cells of 4.7 × 54 m.
	const d, size = 0.000483, 520
	target := space.Grid{CRS: space.LonLatCRS(), Transform: geozarr.Affine{d, 0, -d * size / 2, 0, -d, 85 + d*size/2}, Rows: size, Cols: size}
	if _, err := r.Mosaic(ctx, "surface", target, &MosaicOptions{Level: space.M1}); !errors.Is(err, warp.ErrTooLarge) {
		t.Fatalf("at 1 m: %v", err)
	}
	got, err := r.Mosaic(ctx, "surface", target, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, err := r.Mosaic(ctx, "surface", target, &MosaicOptions{Level: space.M5})
	if err != nil {
		t.Fatal(err)
	}
	cells := 0
	for i := range got {
		if !math.IsNaN(got[i]) {
			cells++
		}
		if math.Float64bits(got[i]) != math.Float64bits(want[i]) {
			t.Fatalf("cell %d: %g, want %g as at 5 m", i, got[i], want[i])
		}
	}
	if cells == 0 {
		t.Error("no cell has a value")
	}
}

// A map of the world shows both caps, with the poles at its edge or inside it.
func TestMosaicWorld(t *testing.T) {
	db := newDB(t)
	zones := []space.Zone{33, space.UPSNorth, space.UPSSouth}
	if err := db.CreateLayer(ctx, Layer{Name: "surface", DataType: "float32", Native: space.KM1, SpatialChunk: 250, Zones: zones}); err != nil {
		t.Fatal(err)
	}
	for _, b := range []space.Box{{West: -180, South: 89, East: 180, North: 90}, {West: 14, South: 45, East: 16, North: 47}, {West: -180, South: -90, East: 180, North: -89}} {
		if _, err := db.Update(ctx, &UpdateOptions{Concurrency: 4}, Patch{Layer: "surface", Source: source.Func{Box: b, At: always}}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	equalArea, err := geozarr.ParseProjString("+proj=laea +lat_0=0 +datum=WGS84")
	if err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]space.Grid{
		"longitude and latitude": {CRS: space.LonLatCRS(), Transform: geozarr.Affine{1, 0, -180, 0, -1, 90}, Rows: 180, Cols: 360},
		"equal area":             {CRS: equalArea, Transform: geozarr.Affine{50_000, 0, -12_700_000, 0, -50_000, 12_700_000}, Rows: 508, Cols: 508},
	} {
		vals, err := r.Mosaic(ctx, "surface", target, nil)
		if err != nil {
			t.Fatal(err)
		}
		cells, holes, worst := map[space.Zone]int{}, map[space.Zone]int{}, 0.0
		for i, v := range vals {
			lon, lat, err := target.CRS.Inverse(target.Centre(i/target.Cols, i%target.Cols))
			if err != nil || !(math.Abs(lat) > 89.35 || math.Abs(lat-46) < 0.6 && math.Abs(lon-15) < 0.6) {
				continue // outside the map's outline, or not wholly in a box
			}
			z := space.ZoneOf(lon, lat)
			cells[z]++
			if math.IsNaN(v) {
				holes[z]++
			} else {
				worst = max(worst, math.Abs(v-surface(lon, lat)))
			}
		}
		t.Logf("%s: cells %v, worst %g m", name, cells, worst)
		if len(cells) != len(zones) || len(holes) > 0 || worst > 0.02 {
			t.Errorf("%s: no value in %v of %v cells, worst difference %g m", name, holes, cells, worst)
		}
	}
}

// No seam at the other two kinds of boundary either.
func TestMosaicAcrossTheAntimeridianAndCap(t *testing.T) {
	db := newDB(t)
	if err := db.CreateLayer(ctx, Layer{Name: "surface", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01, Native: space.M100}); err != nil {
		t.Fatal(err)
	}
	patches := []Patch{
		{Layer: "surface", Source: source.Func{Box: space.Box{West: 179.85, South: 9.9, East: -179.85, North: 10.1}, At: always}},
		{Layer: "surface", Source: source.Func{Box: space.Box{West: 9, South: 83.85, East: 11, North: 84.15}, At: always}},
	}
	if _, err := db.Update(ctx, &UpdateOptions{Concurrency: 4}, patches...); err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	// Centred on the boundary, each in a CRS of one side.
	x1, y1, err := space.Zone(60).CRS().Forward(180, 10)
	if err != nil {
		t.Fatal(err)
	}
	x2, y2, err := space.UPSNorth.CRS().Forward(10, 84)
	if err != nil {
		t.Fatal(err)
	}
	const size = 100
	for name, target := range map[string]space.Grid{
		"the antimeridian": {CRS: space.Zone(60).CRS(), Transform: geozarr.Affine{100, 0, x1 - size*50, 0, -100, y1 + size*50}, Rows: size, Cols: size},
		"84°N":             {CRS: space.UPSNorth.CRS(), Transform: geozarr.Affine{100, 0, x2 - size*50, 0, -100, y2 + size*50}, Rows: size, Cols: size},
	} {
		vals, err := r.Mosaic(ctx, "surface", target, nil)
		if err != nil {
			t.Fatal(err)
		}
		worst := 0.0
		for row := range target.Rows {
			for col := range target.Cols {
				tx, ty := target.Centre(row, col)
				lon, lat, err := target.CRS.Inverse(tx, ty)
				if err != nil {
					t.Fatal(err)
				}
				v := vals[row*target.Cols+col]
				if math.IsNaN(v) {
					t.Fatalf("%s: a hole at %g, %g", name, lon, lat)
				}
				worst = max(worst, math.Abs(v-surface(lon, lat)))
			}
		}
		t.Logf("%s: worst %g m", name, worst)
		if worst > 0.02 {
			t.Errorf("%s: worst difference %g m", name, worst)
		}
	}
}

// Physical values round-trip through packing, with the codec's edge cases.
func TestCodecTypes(t *testing.T) {
	box := space.Box{West: 15, South: 47, East: 15.01, North: 47.01}
	for _, c := range []struct {
		dtype  string
		fill   any
		scale  float64
		offset float64
		value  float64
	}{
		{"int8", int8(-128), 0, 0, -127},
		{"int16", int16(-9999), 0.1, 0, 123.4},
		{"int32", int32(math.MinInt32), 0.01, 0, -10898.17},
		{"int64", int64(-1), 0, 0, 1 << 40},
		{"uint8", uint8(255), 0, 0, 254},
		{"uint16", uint16(0), 0.5, 100, 350},
		{"uint32", uint32(0), 0, 0, 4e9},
		{"uint64", uint64(0), 0, 0, 1 << 50},
		{"float32", nil, 0, 0, 1234.5},
		{"float32", float32(-9999), 0, 0, 1234.5},
		{"float64", nil, 0, 0, 0.1},
		{"float64", float64(-1e30), 2, 1, 0.1},
	} {
		db := newDB(t)
		if err := db.CreateLayer(ctx, Layer{Name: "v", DataType: c.dtype, Fill: c.fill, ScaleFactor: c.scale, AddOffset: c.offset, Native: space.KM1}); err != nil {
			t.Fatalf("%s: %v", c.dtype, err)
		}
		src := source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return c.value, true }}
		if _, err := db.Update(ctx, nil, Patch{Layer: "v", Source: src}); err != nil {
			t.Fatalf("%s: %v", c.dtype, err)
		}
		r, err := db.Reader(ctx, icechunk.AtBranch("main"))
		if err != nil {
			t.Fatal(err)
		}
		ps, err := r.Read(ctx, "v", box, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, v := range ps[0].Float64s() {
			if !math.IsNaN(v) {
				n++
				if math.Abs(v-c.value) > 1e-9*max(math.Abs(c.value), 1) {
					t.Errorf("%s: read %g, wrote %g", c.dtype, v, c.value)
				}
			}
		}
		if n == 0 {
			t.Errorf("%s: no values", c.dtype)
		}
	}
}

// Every integer type stores its least and greatest values that a float64
// holds, and refuses the next float64 past each with ErrRange. 2^63 - 1 and
// 2^64 - 1 aren't float64s: they round to 2^63 and 2^64, past int64 and uint64.
func TestIntegerRange(t *testing.T) {
	box := space.Box{West: 14.9, South: 47.1, East: 14.9, North: 47.1}
	for _, c := range []struct {
		dtype string
		fill  any
		in    []float64
		out   []float64
	}{
		{"int8", int8(1), []float64{-128, 127}, []float64{-129, 128}},
		{"int16", int16(1), []float64{-32768, 32767}, []float64{-32769, 32768}},
		{"int32", int32(1), []float64{-2147483648, 2147483647}, []float64{-2147483649, 2147483648}},
		{"int64", int64(1), []float64{-0x1p63, 0x1p63 - 1024}, []float64{-0x1p63 - 2048, 0x1p63}},
		{"uint8", uint8(1), []float64{0, 255}, []float64{-1, 256}},
		{"uint16", uint16(1), []float64{0, 65535}, []float64{-1, 65536}},
		{"uint32", uint32(1), []float64{0, 4294967295}, []float64{-1, 4294967296}},
		{"uint64", uint64(1), []float64{0, 0x1p64 - 2048}, []float64{-1, 0x1p64}},
	} {
		db := newDB(t)
		if err := db.CreateLayer(ctx, Layer{Name: "v", DataType: c.dtype, Fill: c.fill, Native: space.KM1, Zones: []space.Zone{33}}); err != nil {
			t.Fatalf("%s: %v", c.dtype, err)
		}
		for _, v := range c.out {
			if _, err := db.Update(ctx, nil, Patch{Layer: "v", Source: arrayCell{box, v}}); !errors.Is(err, ErrRange) {
				t.Errorf("%s: writing %.0f: %v, want ErrRange", c.dtype, v, err)
			}
		}
		for _, v := range c.in {
			if _, err := db.Update(ctx, nil, Patch{Layer: "v", Source: arrayCell{box, v}}); err != nil {
				t.Fatalf("%s: writing %.0f: %v", c.dtype, v, err)
			}
			r, err := db.Reader(ctx, icechunk.AtBranch("main"))
			if err != nil {
				t.Fatal(err)
			}
			ps, err := r.Read(ctx, "v", box, 0, nil)
			if err != nil || len(ps) != 1 {
				t.Fatalf("%s: %d pieces, %v", c.dtype, len(ps), err)
			}
			if got := ps[0].Float64s()[0]; got != v {
				t.Errorf("%s: wrote %.0f, read %.0f", c.dtype, v, got)
			}
		}
	}
}

// A raster through geozarr-go: a lat/lon Zarr dataset, as CTrees and the exporter
// read one, across a zone edge.
func TestRasterSource(t *testing.T) {
	const d = 0.002
	const rows, cols = 100, 200
	lons := make([]float64, cols)
	lats := make([]float64, rows)
	vals := make([]float32, rows*cols)
	for c := range lons {
		lons[c] = 11.8 + (float64(c)+0.5)*d
	}
	for r := range lats {
		lats[r] = 60.1 - (float64(r)+0.5)*d
		for c := range lons {
			vals[r*cols+c] = float32(surface(lons[c], lats[r]))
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
	// The source sits in its own Icechunk repository, read as icechunksrc reads one.
	srcRepo, err := icechunk.Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := srcRepo.WritableSession(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := icechunksrc.Write(ctx, w, "", spec, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(ctx, "source", nil); err != nil {
		t.Fatal(err)
	}
	s, err := srcRepo.ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	ds, err := icechunksrc.Open(ctx, s, "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := source.NewRaster(ctx, ds, "dem", nil)
	if err != nil {
		t.Fatal(err)
	}
	db := newDB(t)
	if err := db.CreateLayer(ctx, Layer{Name: "surface", DataType: "float32", Native: space.M100}); err != nil {
		t.Fatal(err)
	}
	res, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: src})
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks[32] == 0 || res.Chunks[33] == 0 {
		t.Errorf("chunks %v", res.Chunks)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	box := space.Box{West: 11.9, South: 59.95, East: 12.1, North: 60.05}
	ps, err := r.Read(ctx, "surface", box, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 {
		t.Fatalf("%d pieces", len(ps))
	}
	for _, p := range ps {
		vals := p.Float64s()
		g := p.Window.Grid()
		n := 0
		for row := range g.Rows {
			for col := range g.Cols {
				v := vals[row*g.Cols+col]
				if math.IsNaN(v) {
					continue
				}
				n++
				x, y := g.Centre(row, col)
				lon, lat, _ := g.CRS.Inverse(x, y)
				if math.Abs(v-surface(lon, lat)) > 0.01 {
					t.Fatalf("zone %s at %g, %g: %g, want %g", p.Window.Zone, lon, lat, v, surface(lon, lat))
				}
			}
		}
		if n == 0 {
			t.Errorf("zone %s has no values", p.Window.Zone)
		}
	}
}

// throttledStore turns away the next n writes of the repo info file, as a
// storage does once R2's 429s outlast its retries.
type throttledStore struct {
	*storage.Memory
	n atomic.Int32
}

func (s *throttledStore) Put(ctx context.Context, key string, data []byte, o *storage.PutOptions) (string, error) {
	if key == "repo" && s.n.Add(-1) >= 0 {
		return "", fmt.Errorf("PUT repo: status 429 (%w)", storage.ErrThrottled)
	}
	return s.Memory.Put(ctx, key, data, o)
}

// An update whose commit the store throttles past its retries fails at once
// with storage.ErrThrottled and commits nothing, so a queue can run the same
// job again later, and that run applies it.
func TestThrottledUpdate(t *testing.T) {
	st := &throttledStore{Memory: storage.NewMemory(nil)}
	db, err := Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	before := commits(t, db)
	patch := Patch{Layer: "surface", Source: source.Func{Box: space.Box{West: 15, South: 47, East: 15.01, North: 47.01}, At: always}}
	st.n.Store(1)
	if _, err := db.Update(ctx, &UpdateOptions{Job: "job-1"}, patch); !errors.Is(err, storage.ErrThrottled) || commits(t, db) != before {
		t.Fatalf("throttled: %v with %d commits, want ErrThrottled with %d", err, commits(t, db), before)
	}
	res, err := db.Update(ctx, &UpdateOptions{Job: "job-1"}, patch)
	if err != nil || res.AlreadyApplied || commits(t, db) != before+1 {
		t.Errorf("run again: %+v, %v with %d commits", res, err, commits(t, db))
	}
}

// An update over UpdateOptions.MaxChunks fails before reading or writing a
// chunk. The count is every chunk the source's bounds cover, in each zone.
func TestMaxChunks(t *testing.T) {
	st := &countingStore{Memory: storage.NewMemory(nil)}
	db, err := Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	// Across 32|33, and across a chunk edge in each zone.
	box := space.Box{West: 11.9, South: 47.05, East: 12.1, North: 47.4}
	want := 0
	for _, w := range space.Cover(box, elevation.Native) {
		for range w.Chunks(1000) {
			want++
		}
	}
	if want < 4 {
		t.Fatalf("the box covers %d chunks; the test wants several per zone", want)
	}
	before := commits(t, db)
	patch := Patch{Layer: "surface", Source: source.Func{Box: box, At: always}}
	_, err = db.Update(ctx, &UpdateOptions{MaxChunks: want - 1}, patch)
	if !errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), fmt.Sprintf("covers %d chunks", want)) {
		t.Fatalf("over the limit: %v", err)
	}
	if st.reads.Load() != 0 || st.writes.Load() != 0 || commits(t, db) != before {
		t.Errorf("over the limit: %d chunk reads, %d chunk writes, %d commits", st.reads.Load(), st.writes.Load(), commits(t, db)-before)
	}
	res, err := db.Update(ctx, &UpdateOptions{MaxChunks: want}, patch)
	if err != nil {
		t.Fatal(err)
	}
	written := 0
	for _, n := range res.Chunks {
		written += n
	}
	if len(res.Chunks) != 2 || written == 0 || written > want {
		t.Errorf("at the limit: %v, %d chunks of %d covered", res.Chunks, written, want)
	}
}
