package utmdb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// The ingest tests' layer and box: 10 m cells in chunks of 250, in a box at
// 84°N on the 32|33 edge, which zones 32, 33 and upsn each hold whole, in a few
// chunks each.
var (
	ingestLayer = Layer{Name: "surface", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01, Units: "m",
		Native: space.M10, SpatialChunk: 250, Zones: ingestZones}
	ingestZones = []space.Zone{32, 33, space.UPSNorth}
	ingestBox   = space.Box{West: 11.9, South: 83.98, East: 12.1, North: 84.02}
)

var errInjected = errors.New("injected failure")

// tracked is a source that counts its fills per zone, and fails one.
type tracked struct {
	source.Func

	mu    sync.Mutex
	fills map[space.Zone]int
	// failAt is the fill of failZone that fails, 0 for none.
	failZone space.Zone
	failAt   int
}

func newTracked(at func(lon, lat float64) (float64, bool)) *tracked {
	return &tracked{Func: source.Func{Box: ingestBox, At: at}, fills: map[space.Zone]int{}}
}

func (s *tracked) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	s.mu.Lock()
	s.fills[w.Zone]++
	n := s.fills[w.Zone]
	s.mu.Unlock()
	if w.Zone == s.failZone && n == s.failAt {
		return errInjected
	}
	return s.Func.Fill(ctx, w, dst, valid)
}

func newIngestDB(t *testing.T, st storage.Storage) *DB {
	t.Helper()
	db, err := Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, ingestLayer); err != nil {
		t.Fatal(err)
	}
	return db
}

// reference is what Update writes from the same source, in one commit.
func reference(t *testing.T, at func(lon, lat float64) (float64, bool)) *DB {
	t.Helper()
	db := newIngestDB(t, storage.NewMemory(nil))
	if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: source.Func{Box: ingestBox, At: at}}); err != nil {
		t.Fatal(err)
	}
	return db
}

// sameCells checks that every zone holds the bytes the reference holds.
func sameCells(t *testing.T, got, want *DB) {
	t.Helper()
	rg, err := got.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	rw, err := want.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range space.Cover(ingestBox, ingestLayer.Native) {
		pg, err := rg.ReadWindow(ctx, "surface", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		pw, err := rw.ReadWindow(ctx, "surface", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(pg.Values.Data, pw.Values.Data) {
			t.Errorf("zone %s differs from Update's", w.Zone)
		}
		if !slices.ContainsFunc(pg.Float64s(), func(v float64) bool { return !math.IsNaN(v) }) {
			t.Errorf("zone %s holds nothing", w.Zone)
		}
	}
}

func stateOf(t *testing.T, db *DB, v icechunk.Version, z space.Zone, src string) ingestState {
	t.Helper()
	s, err := db.repo.ReadonlySession(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	st, err := zoneState(s, "surface", z, src)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func hashOf(lock []byte) string {
	sum := sha256.Sum256(lock)
	return hex.EncodeToString(sum[:])
}

// The acceptance test: an ingest across three zones fails part way through
// the second, on a repository on disk. The first zone is committed with its
// state, the second and third aren't touched, and there's no tag. A rerun in a
// new process skips the first zone, ingests the others, one commit each, and
// tags the tip. The result is what Update writes from the same source.
func TestIngestResumes(t *testing.T) {
	dir := t.TempDir()
	db := newIngestDB(t, storage.NewLocal(dir))
	lock := []byte(`{"files":[{"name":"surface.tif","sha256":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}]}`)
	hash := hashOf(lock)
	opts := &IngestOptions{Source: "test", Lock: lock, Tag: "ingest/test/2026-12-17"}
	before := commits(t, db)

	src := newTracked(always)
	src.failZone, src.failAt = 33, 2 // after one chunk of zone 33
	res, err := db.Ingest(ctx, Patch{Layer: "surface", Source: src}, opts)
	if !errors.Is(err, errInjected) {
		t.Fatalf("first run: %v", err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(res.Snapshots)), []space.Zone{32}) || res.Tag != "" {
		t.Errorf("first run committed %v, tagged %q", res.Snapshots, res.Tag)
	}
	if got := commits(t, db); got != before+1 {
		t.Errorf("first run: %d commits", got-before)
	}
	if src.fills[space.UPSNorth] != 0 {
		t.Errorf("upsn was started: %v", src.fills)
	}
	main := icechunk.AtBranch("main")
	if st := stateOf(t, db, main, 32, "test"); st.Lock != hash || st.Variable != "surface" || st.Chunks == 0 {
		t.Errorf("zone 32's state: %+v", st)
	}
	if st := stateOf(t, db, main, 33, "test"); st.Lock != "" {
		t.Errorf("zone 33 has a state: %+v", st)
	}
	s, err := db.repo.ReadonlySession(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range []space.Zone{33, space.UPSNorth} {
		for _, err := range s.ChunkRefs(ctx, arrayPath(z, "surface", space.M10, "surface")) {
			if err != nil {
				t.Fatal(err)
			}
			t.Errorf("zone %s has chunks after a failed ingest", z)
			break
		}
	}
	if tags, err := db.repo.ListTags(ctx); err != nil || len(tags) != 0 {
		t.Errorf("tags %v, %v", tags, err)
	}
	stored, err := os.ReadFile(filepath.Join(dir, "sources", "test", hash+".lock.json"))
	if err != nil || !bytes.Equal(stored, lock) {
		t.Errorf("the lock on disk: %q, %v", stored, err)
	}

	// A new process.
	db, err = Open(ctx, storage.NewLocal(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	src = newTracked(always)
	res, err = db.Ingest(ctx, Patch{Layer: "surface", Source: src}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Skipped, []space.Zone{32}) || !slices.Equal(slices.Sorted(maps.Keys(res.Snapshots)), []space.Zone{33, space.UPSNorth}) {
		t.Errorf("rerun skipped %v, committed %v", res.Skipped, res.Snapshots)
	}
	if src.fills[32] != 0 || src.fills[33] == 0 || src.fills[space.UPSNorth] == 0 {
		t.Errorf("rerun's fills: %v", src.fills)
	}
	if got := commits(t, db); got != before+3 {
		t.Errorf("%d commits for three zones", got-before)
	}
	tip, err := db.repo.LookupBranch(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if tagged, err := db.repo.LookupTag(ctx, opts.Tag); err != nil || res.Tag != opts.Tag || res.Tagged != tip || tagged != tip {
		t.Errorf("tag %q at %v (%v), want the tip %v", res.Tag, res.Tagged, err, tip)
	}
	for _, z := range ingestZones {
		if st := stateOf(t, db, icechunk.AtTag(opts.Tag), z, "test"); st.Lock != hash || st.Chunks == 0 {
			t.Errorf("zone %s's state at the tag: %+v", z, st)
		}
	}
	// Commit metadata holds the lock's hash, and nothing of the lock.
	n := 0
	for si, err := range db.repo.Ancestry(ctx, main) {
		if err != nil {
			t.Fatal(err)
		}
		if si.Metadata[ingestKey] == nil {
			continue
		}
		n++
		md := maps.Clone(si.Metadata)
		delete(md, "__icechunk") // icechunk's own
		if want := map[string]any{ingestKey: "test", lockKey: hash}; !reflect.DeepEqual(md, want) {
			t.Errorf("metadata %v, want %v", md, want)
		}
	}
	if n != 3 {
		t.Errorf("%d ingest commits", n)
	}
	ref := reference(t, always)
	sameCells(t, db, ref)
	// The state is the only attribute an ingest adds to the layer's groups.
	rs, err := ref.repo.ReadonlySession(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.repo.ReadonlySession(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range ingestZones {
		path := "/" + z.String() + "/surface"
		a, err := got.Attributes(path)
		if err != nil {
			t.Fatal(err)
		}
		b, err := rs.Attributes(path)
		if err != nil {
			t.Fatal(err)
		}
		delete(a, ingestAttr)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s's attributes changed", path)
		}
	}

	// A rerun of a finished ingest does nothing, and finds its tag.
	src = newTracked(always)
	again, err := db.Ingest(ctx, Patch{Layer: "surface", Source: src}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(src.fills) != 0 || len(again.Snapshots) != 0 || !slices.Equal(again.Skipped, ingestZones) || again.Tagged != tip {
		t.Errorf("finished rerun: fills %v, %+v", src.fills, again)
	}
	if got := commits(t, db); got != before+3 {
		t.Errorf("finished rerun committed %d", got-before-3)
	}

	// A new lock is a new ingest: every zone again, and the old tag is refused.
	newLock := []byte(`{"files":[{"name":"surface.tif","sha256":"60303ae22b998861bce3b28f33eec1be758a213c86c93c076dbe9f558c11c752"}]}`)
	src = newTracked(always)
	if _, err := db.Ingest(ctx, Patch{Layer: "surface", Source: src}, &IngestOptions{Source: "test", Lock: newLock, Tag: opts.Tag}); !errors.Is(err, icechunk.ErrAlreadyExists) {
		t.Errorf("a new lock under the old tag: %v", err)
	}
	if len(src.fills) != 3 {
		t.Errorf("new lock's fills: %v", src.fills)
	}
	for _, z := range ingestZones {
		if st := stateOf(t, db, main, z, "test"); st.Lock != hashOf(newLock) {
			t.Errorf("zone %s's state: %+v", z, st)
		}
	}

	// Another source keeps its own state beside the first's.
	other := newTracked(func(lon, lat float64) (float64, bool) { return 7, true })
	res, err = db.Ingest(ctx, Patch{Layer: "surface", Source: other}, &IngestOptions{Source: "other", Lock: []byte(`{}`), Zones: []space.Zone{33}, Tag: "ingest/other/1"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Collect(maps.Keys(res.Snapshots)), []space.Zone{33}) || other.fills[32] != 0 {
		t.Errorf("Zones: committed %v, fills %v", res.Snapshots, other.fills)
	}
	if st := stateOf(t, db, main, 33, "test"); st.Lock != hashOf(newLock) {
		t.Errorf("zone 33 lost test's state: %+v", st)
	}
	if st := stateOf(t, db, main, 33, "other"); st.Lock != hashOf([]byte(`{}`)) {
		t.Errorf("zone 33's state of other: %+v", st)
	}
}

// An ingest split across calls by Zones: each call commits only the zones it
// hasn't done, and the source is tagged by the call that finishes the last
// zone it reaches, not by the first. A call after that finds the tag.
func TestIngestByZoneSubsets(t *testing.T) {
	db := newIngestDB(t, storage.NewMemory(nil))
	lock := []byte(`{"files":[]}`)
	hash := hashOf(lock)
	const tag = "ingest/test/2026-12-18"
	ingest := func(zones ...space.Zone) (*IngestResult, *tracked) {
		t.Helper()
		src := newTracked(always)
		res, err := db.Ingest(ctx, Patch{Layer: "surface", Source: src}, &IngestOptions{Source: "test", Lock: lock, Zones: zones, Tag: tag})
		if err != nil {
			t.Fatalf("Ingest(Zones=%v): %v", zones, err)
		}
		return res, src
	}
	before := commits(t, db)

	res, src := ingest(32)
	if !slices.Equal(slices.Sorted(maps.Keys(res.Snapshots)), []space.Zone{32}) || len(res.Skipped) != 0 ||
		res.Tag != "" || res.Tagged != (icechunk.SnapshotID{}) || !slices.Equal(res.Remaining, []space.Zone{33, space.UPSNorth}) {
		t.Fatalf("Zones=[32]: %+v", res)
	}
	if src.fills[33] != 0 || src.fills[space.UPSNorth] != 0 {
		t.Errorf("Zones=[32] filled %v", src.fills)
	}
	if tags, err := db.repo.ListTags(ctx); err != nil || len(tags) != 0 {
		t.Fatalf("tags after Zones=[32]: %v, %v", tags, err)
	}

	// Zone 32 again, with 33: 32 is skipped, not filled or committed again.
	res, src = ingest(32, 33)
	if !slices.Equal(slices.Sorted(maps.Keys(res.Snapshots)), []space.Zone{33}) || !slices.Equal(res.Skipped, []space.Zone{32}) ||
		res.Tag != "" || !slices.Equal(res.Remaining, []space.Zone{space.UPSNorth}) {
		t.Fatalf("Zones=[32 33]: %+v", res)
	}
	if src.fills[32] != 0 || src.fills[33] == 0 {
		t.Errorf("Zones=[32 33] filled %v", src.fills)
	}
	if got := commits(t, db); got != before+2 {
		t.Fatalf("%d commits after two zones", got-before)
	}

	res, _ = ingest(space.UPSNorth)
	tip, err := db.repo.LookupBranch(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(res.Snapshots)), []space.Zone{space.UPSNorth}) || len(res.Skipped) != 0 ||
		res.Tag != tag || res.Tagged != tip || res.Remaining != nil {
		t.Fatalf("Zones=[upsn]: %+v, tip %v", res, tip)
	}
	if tagged, err := db.repo.LookupTag(ctx, tag); err != nil || tagged != tip {
		t.Errorf("tag at %v (%v), want the tip %v", tagged, err, tip)
	}
	if got := commits(t, db); got != before+3 {
		t.Errorf("%d commits for three zones", got-before)
	}
	for _, z := range ingestZones {
		if st := stateOf(t, db, icechunk.AtTag(tag), z, "test"); st.Lock != hash || st.Chunks == 0 {
			t.Errorf("zone %s's state at the tag: %+v", z, st)
		}
	}
	sameCells(t, db, reference(t, always))

	// A later call for one zone writes nothing and finds the tag.
	res, src = ingest(33)
	if len(res.Snapshots) != 0 || !slices.Equal(res.Skipped, []space.Zone{33}) || res.Tag != tag || res.Tagged != tip || len(src.fills) != 0 {
		t.Errorf("Zones=[33] after the tag: %+v, fills %v", res, src.fills)
	}
	if got := commits(t, db); got != before+3 {
		t.Errorf("the call after the tag committed %d", got-before-3)
	}
}

func TestLegacyPartialIngestTag(t *testing.T) {
	db := newIngestDB(t, storage.NewMemory(nil))
	lock := []byte(`{"files":[]}`)
	const tag = "ingest/test/2026-12-18"
	p := Patch{Layer: "surface", Source: newTracked(always)}
	if _, err := db.Ingest(ctx, p, &IngestOptions{Source: "test", Lock: lock, Zones: []space.Zone{32}, Tag: tag}); err != nil {
		t.Fatal(err)
	}
	partial, err := db.repo.LookupBranch(ctx, db.Branch)
	if err != nil {
		t.Fatal(err)
	}
	// Before #92 the first subset created a completion tag.
	if err := db.repo.CreateTag(ctx, tag, partial); err != nil {
		t.Fatal(err)
	}
	before := commits(t, db)
	if _, err := db.Ingest(ctx, p, &IngestOptions{Source: "test", Lock: lock, Tag: tag}); !errors.Is(err, icechunk.ErrAlreadyExists) {
		t.Fatalf("legacy partial tag: %v, want ErrAlreadyExists", err)
	}
	if got := commits(t, db); got != before {
		t.Fatalf("conflicting tag made %d commits before returning an error", got-before)
	}
	const replacement = tag + "-complete"
	res, err := db.Ingest(ctx, p, &IngestOptions{Source: "test", Lock: lock, Tag: replacement})
	if err != nil || res.Tag != replacement || len(res.Snapshots) != 2 || res.Remaining != nil {
		t.Fatalf("retry with a new tag: %+v, %v", res, err)
	}
	if got, err := db.repo.LookupTag(ctx, tag); err != nil || got != partial {
		t.Errorf("legacy tag changed: %v, %v", got, err)
	}
}

// Zones go a few at once, each its own commit.
func TestIngestZonesAtOnce(t *testing.T) {
	db := newIngestDB(t, storage.NewMemory(nil))
	before := commits(t, db)
	day := time.Now().UTC().Format(time.DateOnly)
	res, err := db.Ingest(ctx, Patch{Layer: "surface", Source: newTracked(always)},
		&IngestOptions{Source: "test", Lock: []byte(`{"v":1}`), ZoneConcurrency: 3, Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Snapshots) != 3 || commits(t, db) != before+3 {
		t.Errorf("committed %v in %d commits", res.Snapshots, commits(t, db)-before)
	}
	later := time.Now().UTC().Format(time.DateOnly)
	if res.Tag != "ingest/test/"+day && res.Tag != "ingest/test/"+later {
		t.Errorf("tag %q", res.Tag)
	}
	sameCells(t, db, reference(t, always))
}

func TestIngestRefuses(t *testing.T) {
	db := newIngestDB(t, storage.NewMemory(nil))
	p := Patch{Layer: "surface", Source: newTracked(always)}
	for name, opts := range map[string]*IngestOptions{
		"no options":      nil,
		"no lock":         {Source: "test"},
		"a lock not JSON": {Source: "test", Lock: []byte("v1")},
		"a source name":   {Source: "a/b", Lock: []byte(`{}`)},
	} {
		if _, err := db.Ingest(ctx, p, opts); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	lock := []byte(`{}`)
	wide := Patch{Layer: "surface", Source: source.Func{Box: space.Box{West: 17.9, South: 60, East: 18.1, North: 60.1}, At: always}}
	if _, err := db.Ingest(ctx, wide, &IngestOptions{Source: "test", Lock: lock}); !errors.Is(err, ErrZone) {
		t.Errorf("a zone the layer doesn't use: %v", err)
	}
	if _, err := db.Ingest(ctx, wide, &IngestOptions{Source: "test", Lock: lock, Zones: []space.Zone{33}, Tag: "t"}); err != nil {
		t.Errorf("limited to the layer's zones: %v", err)
	}
	nad := Patch{Layer: "surface", Source: frameSource{source.Func{Box: ingestBox, At: always}}}
	if _, err := db.Ingest(ctx, nad, &IngestOptions{Source: "test", Lock: lock}); !errors.Is(err, ErrFrame) {
		t.Errorf("another frame: %v", err)
	}
}

// frameSource is a source in NAD83.
type frameSource struct{ source.Func }

func (frameSource) Frame() space.Frame { return space.Frame{Horizontal: "NAD83(2011)"} }
