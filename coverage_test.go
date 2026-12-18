package utmdb

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"sync"
	"testing"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// Enumerating each footprint's chunks is a deliberately simple independent
// check of the row-interval union. The full chunk window is the position key.
func naiveCandidates(boxes []space.Box, level space.Level, size uint64) map[space.Window]bool {
	set := map[space.Window]bool{}
	for _, b := range boxes {
		for _, w := range space.Cover(b, level) {
			for c := range w.Chunks(size) {
				set[c.Chunk(size)] = true
			}
		}
	}
	return set
}

func TestSparseCoverageWindows(t *testing.T) {
	boxes := []space.Box{
		{West: 11.94, South: 83.945, East: 12.02, North: 83.965},
		{West: 11.98, South: 83.955, East: 12.06, North: 83.975},
		{West: 11.96, South: 84.025, East: 12.04, North: 84.045},
		{West: 179.97, South: -80.01, East: -179.96, North: -79.99},
		{West: 179.98, South: -80.005, East: -179.97, North: -79.985},
	}
	boxes = append(boxes, boxes[0]) // repeated inventory entry must not repeat a chunk
	for _, size := range []uint64{1000, 500, 250} {
		for _, level := range []space.Level{space.M25, space.M10, space.KM1} {
			windows, n, err := coverageWindows(t.Context(), boxes, level, size)
			if err != nil {
				t.Fatal(err)
			}
			want := naiveCandidates(boxes, level, size)
			got := map[space.Window]bool{}
			for _, w := range windows {
				for c := range w.Chunks(size) {
					if c != c.Chunk(size) || got[c] {
						t.Fatalf("partial or repeated candidate %v", c)
					}
					got[c] = true
				}
			}
			if n != len(want) || !maps.Equal(want, got) {
				t.Fatalf("%s chunk %d planned %d/%d candidates, want %d", level, size, len(got), n, len(want))
			}
			if len(windows) > n {
				t.Fatal("more windows than chunks")
			}
			reversed := slices.Clone(boxes)
			slices.Reverse(reversed)
			again, count, err := coverageWindows(t.Context(), reversed, level, size)
			if err != nil || count != n || !slices.Equal(windows, again) {
				t.Fatalf("plan depends on footprint order: %d, %v", count, err)
			}
		}
	}
}

type levelBoundsSource struct {
	source.Func
	box  space.Box
	seen space.Level
}

func (s *levelBoundsSource) BoundsAt(_ context.Context, level space.Level) (space.Box, error) {
	s.seen = level
	return s.box, nil
}

func TestCoverageBoundsFallback(t *testing.T) {
	l := &layerInfo{native: space.M25}
	levelSource := &levelBoundsSource{Func: source.Func{Box: sparseBox}, box: ingestBox}
	for _, tc := range []struct {
		src Source
		box space.Box
	}{{source.Func{Box: sparseBox}, sparseBox}, {levelSource, ingestBox}} {
		u := &patchRun{src: tc.src, layer: l, chunk: 250}
		n, err := u.plan(t.Context())
		want := space.Cover(tc.box, l.native)
		if err != nil || !slices.Equal(u.windows, want) || n != len(naiveCandidates([]space.Box{tc.box}, l.native, u.chunk)) {
			t.Fatalf("rectangular fallback changed: %v, %d, %v", u.windows, n, err)
		}
	}
	if levelSource.seen != l.native {
		t.Fatal("BoundsAt did not receive native level")
	}
}

func TestSparseCoverageRefusals(t *testing.T) {
	for _, box := range []space.Box{
		{West: math.NaN()}, {North: math.Inf(1)}, {West: -181},
		{South: -91}, {North: 91}, {South: 2, North: 1},
	} {
		if _, _, err := coverageWindows(t.Context(), []space.Box{box}, space.M25, 1000); err == nil {
			t.Fatalf("accepted invalid coverage %+v", box)
		}
	}
	for _, layout := range []struct {
		level space.Level
		chunk uint64
	}{{0, 1000}, {7, 1000}, {space.M25, 0}, {space.M25, 128}} {
		if _, _, err := coverageWindows(t.Context(), nil, layout.level, layout.chunk); err == nil {
			t.Fatalf("accepted invalid layout %+v", layout)
		}
	}
	if w, n, err := coverageWindows(t.Context(), nil, space.M25, 1000); err != nil || len(w) != 0 || n != 0 {
		t.Fatalf("empty coverage: %v, %d, %v", w, n, err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := coverageWindows(canceled, []space.Box{ingestBox}, space.M25, 1000); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled coverage: %v", err)
	}
}

func TestIngestZonePlanLayout(t *testing.T) {
	l := &layerInfo{Name: "surface", native: space.M25, SpatialChunk: 1000, zones: []space.Zone{34}}
	w := space.Window{Zone: 34, Level: space.M25, Row: 100, Col: 200, Rows: 20, Cols: 30}
	valid := ingestZonePlan{zone: 34, level: space.M25, chunk: 1000, windows: []space.Window{w}}
	if err := valid.check(l); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []ingestZonePlan{
		{zone: 35, level: space.M25, chunk: 1000, windows: []space.Window{w}},
		{zone: 34, level: space.M10, chunk: 1000, windows: []space.Window{w}},
		{zone: 34, level: space.M25, chunk: 250, windows: []space.Window{w}},
		{zone: 34, level: space.M25, chunk: 1000},
		{zone: 34, level: space.M25, chunk: 1000, windows: []space.Window{{Zone: 35, Level: space.M25, Rows: 1, Cols: 1}}},
		{zone: 34, level: space.M25, chunk: 1000, windows: []space.Window{{Zone: 34, Level: space.M50, Rows: 1, Cols: 1}}},
		{zone: 34, level: space.M25, chunk: 1000, windows: []space.Window{{Zone: 34, Level: space.M25, Row: math.MaxUint64, Rows: 1, Cols: 1}}},
	} {
		if err := bad.check(l); err == nil {
			t.Fatalf("accepted invalid plan %+v", bad)
		}
	}
}

var sparseBox = space.Box{West: 11.94, South: 83.945, East: 12.06, North: 84.045}
var sparseFootprints = []space.Box{
	{West: 11.94, South: 83.945, East: 12.02, North: 83.965},
	{West: 11.98, South: 83.955, East: 12.06, North: 83.975},
	{West: 11.96, South: 84.025, East: 12.04, North: 84.045},
	{West: 11.94, South: 83.945, East: 12.02, North: 83.965},
}

func sparseValue(lon, lat float64) (float64, bool) {
	for _, box := range sparseFootprints {
		if lon >= box.West && lon <= box.East && lat >= box.South && lat <= box.North {
			return 1.25, true
		}
	}
	return 0, false
}

// The merge would visibly overcount if a chunk or cell is applied twice.
func sparseAdd(old, value float64) float64 {
	if math.IsNaN(old) {
		return value
	}
	return old + value
}

type sparseTestSource struct {
	source.Func
	boxes    []space.Box
	mu       sync.Mutex
	fills    map[space.Window]int
	level    space.Level
	failZone space.Zone
	failSeen int
}

func newSparseSource() *sparseTestSource {
	return &sparseTestSource{Func: source.Func{Box: sparseBox, At: sparseValue}, boxes: slices.Clone(sparseFootprints), fills: map[space.Window]int{}}
}

func (s *sparseTestSource) Bounds(context.Context) (space.Box, error) {
	return space.Box{}, errors.New("sparse source Bounds used")
}

func (s *sparseTestSource) BoundsAt(context.Context, space.Level) (space.Box, error) {
	return space.Box{}, errors.New("sparse source BoundsAt used")
}

func (s *sparseTestSource) CoverageAt(_ context.Context, level space.Level) ([]space.Box, error) {
	s.level = level
	return slices.Clone(s.boxes), nil
}

func (s *sparseTestSource) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	s.mu.Lock()
	s.fills[w]++
	fail := false
	if w.Zone == s.failZone {
		s.failSeen++
		fail = s.failSeen == 2
	}
	s.mu.Unlock()
	if fail {
		return errInjected
	}
	return s.Func.Fill(ctx, w, dst, valid)
}

// Held may omit a planned chunk whose conservative projected window has no
// cell in the zone. All remaining candidates must reach Fill exactly once.
func assertSparseFills(t *testing.T, src *sparseTestSource, zones []space.Zone) {
	t.Helper()
	want := map[space.Window]int{}
	for c := range naiveCandidates(sparseFootprints, ingestLayer.Native, ingestLayer.SpatialChunk) {
		if _, none := c.Held(); !none && slices.Contains(zones, c.Zone) {
			want[c] = 1
		}
	}
	if !maps.Equal(src.fills, want) || src.level != ingestLayer.Native {
		t.Fatalf("fills %v, want %v, level %s", src.fills, want, src.level)
	}
}

func compareSparseReference(t *testing.T, got *DB) {
	t.Helper()
	want := newIngestDB(t, storage.NewMemory(nil))
	if _, err := want.Update(ctx, nil, Patch{Layer: "surface", Source: source.Func{Box: sparseBox, At: sparseValue}, Merge: sparseAdd}); err != nil {
		t.Fatal(err)
	}
	rg, err := got.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	rw, err := want.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range space.Cover(sparseBox, ingestLayer.Native) {
		a, err := rg.ReadWindow(ctx, "surface", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := rw.ReadWindow(ctx, "surface", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a.Values.Data, b.Values.Data) {
			t.Fatalf("sparse zone %s differs from rectangular data", w.Zone)
		}
		if !slices.ContainsFunc(a.Float64s(), func(v float64) bool { return v == 1.25 }) ||
			!slices.ContainsFunc(a.Float64s(), math.IsNaN) {
			t.Fatalf("zone %s needs both valid data and gaps", w.Zone)
		}
	}
}

func TestSparseUpdate(t *testing.T) {
	db := newIngestDB(t, storage.NewMemory(nil))
	src := newSparseSource()
	p := Patch{Layer: "surface", Source: src, Merge: sparseAdd}
	n := len(naiveCandidates(sparseFootprints, ingestLayer.Native, ingestLayer.SpatialChunk))
	full := len(naiveCandidates([]space.Box{sparseBox}, ingestLayer.Native, ingestLayer.SpatialChunk))
	if n >= full {
		t.Fatalf("fixture has no sparse reduction: %d/%d", n, full)
	}
	before := commits(t, db)
	if _, err := db.Update(ctx, &UpdateOptions{MaxChunks: n - 1}, p); !errors.Is(err, ErrTooLarge) || len(src.fills) != 0 || commits(t, db) != before {
		t.Fatalf("candidate limit did not refuse before writes: %v, fills %v", err, src.fills)
	}
	if _, err := db.Update(ctx, &UpdateOptions{MaxChunks: n, Concurrency: 2}, p); err != nil {
		t.Fatal(err)
	}
	if commits(t, db) != before+1 {
		t.Fatal("sparse update did not commit atomically")
	}
	assertSparseFills(t, src, ingestZones)
	compareSparseReference(t, db)
	t.Logf("sparse %d candidate chunks vs rectangular %d", n, full)
}

func TestSparseIngestResume(t *testing.T) {
	dir := t.TempDir()
	st := storage.NewLocal(dir)
	db := newIngestDB(t, st)
	before := commits(t, db)
	lock := []byte(`{"coverage":"overlapping-and-disjoint-v1"}`)
	opts := &IngestOptions{Source: "sparse", Lock: lock, Tag: "ingest/sparse/v1"}
	src := newSparseSource()
	src.failZone = 33
	p := Patch{Layer: "surface", Source: src, Merge: sparseAdd}
	first, err := db.Ingest(ctx, p, opts)
	if !errors.Is(err, errInjected) || first == nil || !slices.Equal(slices.Sorted(maps.Keys(first.Snapshots)), []space.Zone{32}) || first.Tag != "" || src.failSeen != 2 || commits(t, db) != before+1 {
		t.Fatalf("first sparse ingest %+v, %v", first, err)
	}
	if st := stateOf(t, db, icechunk.AtBranch("main"), 33, "sparse"); st.Lock != "" {
		t.Fatalf("interrupted zone has state %+v", st)
	}
	if raw, err := st.Get(ctx, LockKey(opts.Source, hashOf(lock)), nil); err != nil || !bytes.Equal(raw, lock) {
		t.Fatalf("source lock mismatch: %v", err)
	}
	for w := range src.fills {
		if w.Zone == space.UPSNorth {
			t.Fatal("started third zone despite failure")
		}
	}
	// Only zone 32's completed plan must have been applied exactly once.
	for w := range src.fills {
		if w.Zone == 33 {
			delete(src.fills, w)
		}
	}
	assertSparseFills(t, src, []space.Zone{32})
	db, err = Open(ctx, storage.NewLocal(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	src = newSparseSource()
	slices.Reverse(src.boxes)
	p.Source = src
	res, err := db.Ingest(ctx, p, opts)
	if err != nil || !slices.Equal(res.Skipped, []space.Zone{32}) || !slices.Equal(slices.Sorted(maps.Keys(res.Snapshots)), []space.Zone{33, space.UPSNorth}) || res.Tag != opts.Tag || commits(t, db) != before+3 {
		t.Fatalf("resumed sparse ingest %+v, %v", res, err)
	}
	assertSparseFills(t, src, []space.Zone{33, space.UPSNorth})
	for _, z := range ingestZones {
		st := stateOf(t, db, icechunk.AtTag(opts.Tag), z, opts.Source)
		if st.Lock != hashOf(lock) || st.Chunks == 0 {
			t.Fatalf("zone %s state %+v", z, st)
		}
	}
	fills := maps.Clone(src.fills)
	tip := res.Tagged
	res, err = db.Ingest(ctx, p, opts)
	if err != nil || !slices.Equal(res.Skipped, ingestZones) || len(res.Snapshots) != 0 || res.Tagged != tip || !maps.Equal(fills, src.fills) || commits(t, db) != before+3 {
		t.Fatalf("repeated ingest %+v, %v", res, err)
	}
	compareSparseReference(t, db)
}

func TestSparseIngestRejectsInvalidCoverageBeforeLock(t *testing.T) {
	st := storage.NewMemory(nil)
	db := newIngestDB(t, st)
	src := newSparseSource()
	src.boxes = append(src.boxes, space.Box{East: math.NaN()})
	opts := &IngestOptions{Source: "sparse", Lock: []byte(`{"v":1}`)}
	before := commits(t, db)
	if _, err := db.Ingest(ctx, Patch{Layer: "surface", Source: src}, opts); err == nil || len(src.fills) != 0 || commits(t, db) != before {
		t.Fatalf("invalid coverage wrote or committed: %v", err)
	}
	if _, err := st.Get(ctx, LockKey(opts.Source, hashOf(opts.Lock)), nil); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("invalid coverage stored lock: %v", err)
	}
}
