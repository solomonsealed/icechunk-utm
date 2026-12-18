package utmdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// The point the tests' updates write to.
const promoteLon, promoteLat = 15.005, 47.005

// stagedGrid makes a grid with the surface layer, as ingest would in staging.
func stagedGrid(t *testing.T) (*storage.Memory, *DB) {
	t.Helper()
	st := storage.NewMemory(nil)
	db, err := Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, elevation); err != nil {
		t.Fatal(err)
	}
	return st, db
}

// add sets the cells around the tests' point to v, in one commit.
func add(db *DB, job string, v float64) (icechunk.SnapshotID, error) {
	box := space.Box{West: promoteLon - 0.005, South: promoteLat - 0.005, East: promoteLon + 0.005, North: promoteLat + 0.005}
	res, err := db.Update(ctx, &UpdateOptions{Job: job}, Patch{Layer: "surface", Source: source.Func{
		Box: box, At: func(lon, lat float64) (float64, bool) { return v, true },
	}})
	if err != nil {
		return icechunk.SnapshotID{}, err
	}
	return res.Snapshot, nil
}

func addAt(t *testing.T, db *DB, job string, v float64) icechunk.SnapshotID {
	t.Helper()
	id, err := add(db, job, v)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// cell reads the surface layer at the tests' point.
func cell(t *testing.T, st storage.Storage, v icechunk.Version) float64 {
	t.Helper()
	db, err := Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := r.Read(ctx, "surface", space.Box{West: promoteLon, South: promoteLat, East: promoteLon, North: promoteLat}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || len(ps[0].Float64s()) != 1 {
		t.Fatalf("%d pieces for a point", len(ps))
	}
	return ps[0].Float64s()[0]
}

// objects returns what a storage holds under the prefixes Promote copies, and
// its repo object.
func objects(t *testing.T, st storage.Storage) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, prefix := range append(slices.Clone(promoted), repoKey) {
		keys, err := st.(storage.Lister).List(ctx, prefix)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if out[k], err = st.Get(ctx, k, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	return out
}

// holds checks that the target holds every object of staging, unchanged.
func holds(t *testing.T, target, staging storage.Storage) {
	t.Helper()
	have := objects(t, target)
	for k, v := range objects(t, staging) {
		if !bytes.Equal(have[k], v) {
			t.Errorf("the target's %s isn't staging's", k)
		}
	}
}

func history(t *testing.T, st storage.Storage, v icechunk.Version) []icechunk.SnapshotID {
	t.Helper()
	r, err := icechunk.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ids []icechunk.SnapshotID
	for si, err := range r.Ancestry(ctx, v) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, si.ID)
	}
	return ids
}

func TestPromote(t *testing.T) {
	staging, db := stagedGrid(t)
	first := addAt(t, db, "a", 3)
	if err := db.Repository().CreateTag(ctx, "ingest/a/2026-12-17", first); err != nil {
		t.Fatal(err)
	}

	// The first promotion, to an empty target on disk.
	target := storage.NewLocal(t.TempDir())
	res, err := Promote(ctx, target, staging, nil)
	if err != nil {
		t.Fatal(err)
	}
	n := len(objects(t, staging)) - 1
	if res.Copied != n || res.Present != 0 || res.AlreadyPromoted {
		t.Errorf("first promotion: %+v, want %d copied", res, n)
	}
	holds(t, target, staging)
	if got, want := history(t, target, icechunk.AtBranch("main")), history(t, staging, icechunk.AtBranch("main")); !slices.Equal(got, want) {
		t.Errorf("main's history %v, want %v", got, want)
	}
	if v := cell(t, target, icechunk.AtTag("ingest/a/2026-12-17")); v != 3 {
		t.Errorf("at the tag: %g", v)
	}

	res, err = Promote(ctx, target, staging, nil)
	if err != nil || !res.AlreadyPromoted || res.Copied != 0 {
		t.Errorf("again: %+v, %v", res, err)
	}

	// The next ingest: staging is copied from the target and adds to it.
	next := storage.NewMemory(nil)
	if _, err := Promote(ctx, next, target, nil); err != nil {
		t.Fatal(err)
	}
	ndb, err := Open(ctx, next, nil)
	if err != nil {
		t.Fatal(err)
	}
	second := addAt(t, ndb, "b", 5)
	before, err := target.Get(ctx, repoKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err = Promote(ctx, target, next, nil)
	if err != nil {
		t.Fatal(err)
	}
	if added := len(objects(t, next)) - 1 - n; res.Copied != added || res.Present != n {
		t.Errorf("second promotion: %+v, want %d copied and %d present", res, added, n)
	}
	holds(t, target, next)
	if got := history(t, target, icechunk.AtBranch("main")); got[0] != second || got[1] != first {
		t.Errorf("main's history %v, want %v then %v", got, second, first)
	}
	if v := cell(t, target, icechunk.AtBranch("main")); v != 5 {
		t.Errorf("at main: %g", v)
	}
	if v := cell(t, target, icechunk.AtTag("ingest/a/2026-12-17")); v != 3 {
		t.Errorf("at the tag: %g", v)
	}

	// The replaced repo object is kept, as the spec requires.
	nextObjects := objects(t, next)
	var kept []string
	for k, v := range objects(t, target) {
		if _, ok := nextObjects[k]; !ok {
			kept = append(kept, k)
			if !bytes.Equal(v, before) {
				t.Errorf("%s isn't the replaced repo object", k)
			}
		}
	}
	if len(kept) != 1 || !strings.HasPrefix(kept[0], "overwritten/repo.") {
		t.Errorf("the target's own objects: %v", kept)
	}
}

// The README's flow: ingest into staging, then promote. The lock that every
// zone's state names reaches the target before any snapshot does, so a rerun
// of the ingest on the target finds it and every zone done, and so does a
// staging repository forked from the target. Nothing else under sources/, and
// nothing at staging's root, is promoted.
func TestPromoteAfterIngest(t *testing.T) {
	staging := storage.NewMemory(nil)
	db := newIngestDB(t, staging)
	lock := []byte(`{"files":[{"name":"a.tif","sha256":"00"}]}`)
	const tag = "ingest/test/2026-12-18"
	p := Patch{Layer: "surface", Source: source.Func{Box: ingestBox, At: always}}
	opts := &IngestOptions{Source: "test", Lock: lock, Tag: tag}
	res, err := db.Ingest(ctx, p, opts)
	if err != nil {
		t.Fatal(err)
	}
	key := LockKey("test", res.Lock)
	// Not the repository's: a file beside the lock, another repository under
	// sources/, and a local storage's write lock at the root.
	for _, k := range []string{"sources/test/notes.txt", "sources/patch-1/repo", ".icechunk-go.lock"} {
		if _, err := staging.Put(ctx, k, []byte("x"), nil); err != nil {
			t.Fatal(err)
		}
	}

	mem := storage.NewMemory(nil)
	target := &hooked{Memory: mem, before: func(k string) error {
		if strings.HasPrefix(k, "snapshots/") {
			if _, err := mem.Get(ctx, key, nil); err != nil {
				t.Errorf("%s reached the target before the lock: %v", k, err)
			}
		}
		return nil
	}}
	if _, err := Promote(ctx, target, staging, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := mem.List(ctx, "sources/"); err != nil || !slices.Equal(got, []string{key}) {
		t.Fatalf("the target's sources/: %v, %v; want %s", got, err, key)
	}
	if stored, err := mem.Get(ctx, key, nil); err != nil || !bytes.Equal(stored, lock) {
		t.Errorf("the target's lock: %q, %v", stored, err)
	}
	if _, err := mem.Get(ctx, ".icechunk-go.lock", nil); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("the root's write lock was promoted: %v", err)
	}
	// Simulate a target promoted before locks were included. Repeating the
	// promotion must backfill its missing lock without changing its repo object.
	repoBefore, err := mem.Get(ctx, repoKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	repaired, err := Promote(ctx, target, staging, nil)
	if err != nil || !repaired.AlreadyPromoted || repaired.Copied != 1 {
		t.Fatalf("repair: %+v, %v", repaired, err)
	}
	if stored, err := mem.Get(ctx, key, nil); err != nil || !bytes.Equal(stored, lock) {
		t.Errorf("repaired lock: %q, %v", stored, err)
	}
	if after, err := mem.Get(ctx, repoKey, nil); err != nil || !bytes.Equal(after, repoBefore) {
		t.Error("repair changed the target's repo object")
	}

	tdb, err := Open(ctx, mem, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range ingestZones {
		if st := stateOf(t, tdb, icechunk.AtTag(tag), z, "test"); st.Lock != res.Lock {
			t.Errorf("zone %s's state on the target: %+v", z, st)
		}
	}
	held := func() int {
		keys, err := mem.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		return len(keys)
	}
	before := held()
	again, err := tdb.Ingest(ctx, p, opts)
	if err != nil || len(again.Snapshots) != 0 || !slices.Equal(again.Skipped, ingestZones) || again.Tagged != res.Tagged {
		t.Errorf("rerun on the target: %+v, %v", again, err)
	}
	if got := held(); got != before {
		t.Errorf("the rerun on the target stored %d objects", got-before)
	}

	next := storage.NewMemory(nil)
	if _, err := Promote(ctx, next, mem, nil); err != nil {
		t.Fatal(err)
	}
	if stored, err := next.Get(ctx, key, nil); err != nil || !bytes.Equal(stored, lock) {
		t.Errorf("the next staging's lock: %q, %v", stored, err)
	}
}

var errBroken = errors.New("broken")

// hooked is a target whose writes can fail, before or after they land, or look
// at the target as it is.
type hooked struct {
	*storage.Memory
	before, after func(key string) error
}

func (h *hooked) Put(ctx context.Context, key string, data []byte, opts *storage.PutOptions) (string, error) {
	if h.before != nil {
		if err := h.before(key); err != nil {
			return "", err
		}
	}
	v, err := h.Memory.Put(ctx, key, data, opts)
	if err == nil && h.after != nil {
		err = h.after(key)
	}
	return v, err
}

func TestPromoteResumes(t *testing.T) {
	staging, db := stagedGrid(t)
	addAt(t, db, "a", 3)
	total := len(objects(t, staging)) - 1

	// Interrupted halfway through a first promotion.
	target := &hooked{Memory: storage.NewMemory(nil)}
	var puts atomic.Int64
	target.before = func(string) error {
		if puts.Add(1) > int64(total/2) {
			return errBroken
		}
		return nil
	}
	if _, err := Promote(ctx, target, staging, nil); !errors.Is(err, errBroken) {
		t.Fatalf("interrupted: %v", err)
	}
	if _, err := icechunk.Open(ctx, target.Memory, nil); !errors.Is(err, icechunk.ErrRepositoryNotFound) {
		t.Errorf("a reader of the interrupted target: %v", err)
	}
	copied := len(objects(t, target.Memory))
	if copied == 0 || copied >= total {
		t.Fatalf("%d of %d objects copied before the interruption", copied, total)
	}
	target.before = nil
	res, err := Promote(ctx, target, staging, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Present != copied || res.Copied != total-copied {
		t.Errorf("resumed: %+v, want %d present and %d copied", res, copied, total-copied)
	}
	holds(t, target.Memory, staging)

	// Interrupted while copying the next ingest's snapshot: the target stays
	// as it was.
	addAt(t, db, "b", 5)
	target.before = func(key string) error {
		if strings.HasPrefix(key, "snapshots/") {
			return errBroken
		}
		return nil
	}
	if _, err := Promote(ctx, target, staging, nil); !errors.Is(err, errBroken) {
		t.Fatalf("interrupted: %v", err)
	}
	if v := cell(t, target.Memory, icechunk.AtBranch("main")); v != 3 {
		t.Errorf("main after the interruption: %g", v)
	}
	target.before = nil
	if _, err := Promote(ctx, target, staging, nil); err != nil {
		t.Fatal(err)
	}
	if v := cell(t, target.Memory, icechunk.AtBranch("main")); v != 5 {
		t.Errorf("main after resuming: %g", v)
	}

	// The repo object's write lands, but its answer is lost.
	addAt(t, db, "c", 7)
	target.after = func(key string) error {
		if key == repoKey {
			return errBroken
		}
		return nil
	}
	if _, err := Promote(ctx, target, staging, nil); !errors.Is(err, errBroken) {
		t.Fatalf("lost answer: %v", err)
	}
	target.after = nil
	if res, err := Promote(ctx, target, staging, nil); err != nil || !res.AlreadyPromoted {
		t.Errorf("after a lost answer: %+v, %v", res, err)
	}

	// The store retried the write and found the object changed, by that write.
	addAt(t, db, "d", 9)
	var once sync.Once
	target.after = func(key string) (err error) {
		if key == repoKey {
			once.Do(func() { err = storage.ErrPreconditionFailed })
		}
		return err
	}
	if res, err := Promote(ctx, target, staging, nil); err != nil || res.AlreadyPromoted {
		t.Errorf("a retried write: %+v, %v", res, err)
	}
	target.after = nil
	if v := cell(t, target.Memory, icechunk.AtBranch("main")); v != 9 {
		t.Errorf("main: %g", v)
	}
	holds(t, target.Memory, staging)
}

// pinned is a storage whose repo object is fixed: a reader that knows
// staging's snapshot ids, and opens them by id.
type pinned struct {
	storage.Storage
	repo []byte
}

func (p pinned) Get(ctx context.Context, key string, o *storage.GetOptions) ([]byte, error) {
	if key == repoKey {
		return p.repo, nil
	}
	return p.Storage.Get(ctx, key, o)
}

// readChunks reads every chunk of every array of a session.
func readChunks(s *icechunk.Session) (map[string]string, error) {
	nodes, err := s.Nodes()
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, n := range nodes {
		if n.Type != icechunk.ArrayNode {
			continue
		}
		for e, err := range s.ChunkRefs(ctx, n.Path) {
			if err != nil {
				return nil, err
			}
			data, ok, err := s.GetChunk(ctx, n.Path, e.Coords)
			if err != nil || !ok {
				return nil, fmt.Errorf("%s %v: %v, %v", n.Path, e.Coords, ok, err)
			}
			out[fmt.Sprint(n.Path, e.Coords)] = string(data)
		}
	}
	return out, nil
}

// chunksOf reads every snapshot a repository lists.
func chunksOf(t *testing.T, st storage.Storage) map[icechunk.SnapshotID]map[string]string {
	t.Helper()
	r, err := icechunk.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	info, err := r.RepoInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := map[icechunk.SnapshotID]map[string]string{}
	for _, si := range info.Snapshots {
		s, err := r.ReadonlySession(ctx, icechunk.AtSnapshot(si.ID))
		if err != nil {
			t.Fatal(err)
		}
		if out[si.ID], err = readChunks(s); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// checkReaders reads the target as two readers would while a promotion runs.
// One reads main through the target's repo object, and must find it at one of
// tips. The other knows staging's snapshot ids, from its repo object, and
// opens each snapshot whose file the target holds. Both must read every chunk
// as staging does. It runs in the promotion's goroutines.
func checkReaders(t *testing.T, target storage.Storage, repo []byte, want map[icechunk.SnapshotID]map[string]string, tips []icechunk.SnapshotID) {
	check := func(r *icechunk.Repository, v icechunk.Version) {
		s, err := r.ReadonlySession(ctx, v)
		if err != nil {
			t.Errorf("%v: %v", v, err)
			return
		}
		if v == icechunk.AtBranch("main") && !slices.Contains(tips, s.SnapshotID()) {
			t.Errorf("main at %s, want one of %v", s.SnapshotID(), tips)
		}
		got, err := readChunks(s)
		if err != nil {
			t.Errorf("%v: %v", v, err)
		} else if !maps.Equal(got, want[s.SnapshotID()]) {
			t.Errorf("%v: %d chunks differ from staging's %d", v, len(got), len(want[s.SnapshotID()]))
		}
	}
	if r, err := icechunk.Open(ctx, target, nil); err == nil {
		check(r, icechunk.AtBranch("main"))
	} else if !errors.Is(err, icechunk.ErrRepositoryNotFound) {
		t.Error(err)
	}
	r, err := icechunk.Open(ctx, pinned{target, repo}, nil)
	if err != nil {
		t.Error(err)
		return
	}
	for id := range want {
		if _, err := target.Get(ctx, "snapshots/"+id.String(), nil); err == nil {
			check(r, icechunk.AtSnapshot(id))
		}
	}
}

func TestPromoteReaders(t *testing.T) {
	staging, db := stagedGrid(t)
	target := &hooked{Memory: storage.NewMemory(nil)}
	var tips []icechunk.SnapshotID
	for i, v := range []float64{3, 5} {
		tip := addAt(t, db, fmt.Sprint(i), v)
		repo, err := staging.Get(ctx, repoKey, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := chunksOf(t, staging)
		tips = append(tips, tip)
		var checks atomic.Int64
		target.after = func(string) error {
			checkReaders(t, target.Memory, repo, want, tips)
			checks.Add(1)
			return nil
		}
		res, err := Promote(ctx, target, staging, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Each object copied, and the repo object.
		if c := checks.Load(); int(c) < res.Copied+1 {
			t.Errorf("%d checks for %d objects", c, res.Copied)
		}
		target.after = nil
		if r := history(t, target.Memory, icechunk.AtBranch("main")); r[0] != tip {
			t.Errorf("main at %s, want %s", r[0], tip)
		}
	}
}

func TestPromoteRefusesDivergedTargets(t *testing.T) {
	main := func(t *testing.T, st storage.Storage) (*icechunk.Repository, icechunk.SnapshotID) {
		t.Helper()
		r, err := icechunk.Open(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		id, err := r.LookupBranch(ctx, "main")
		if err != nil {
			t.Fatal(err)
		}
		return r, id
	}
	for _, c := range []struct {
		name    string
		diverge func(t *testing.T, target storage.Storage) error
	}{
		{"a commit of its own", func(t *testing.T, target storage.Storage) error {
			tdb, err := Open(ctx, target, nil)
			if err != nil {
				return err
			}
			_, err = add(tdb, "own", 9)
			return err
		}},
		{"a branch of its own", func(t *testing.T, target storage.Storage) error {
			r, id := main(t, target)
			return r.CreateBranch(ctx, "scratch", id)
		}},
		{"a tag of its own", func(t *testing.T, target storage.Storage) error {
			r, id := main(t, target)
			return r.CreateTag(ctx, "v2026.12", id)
		}},
		{"a config of its own", func(t *testing.T, target storage.Storage) error {
			r, _ := main(t, target)
			return r.SetManifestSplitting(ctx, nil)
		}},
		{"another repository", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			staging, db := stagedGrid(t)
			addAt(t, db, "a", 3)
			target := storage.NewMemory(nil)
			if c.diverge == nil {
				if _, err := icechunk.Create(ctx, target, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := Promote(ctx, target, staging, nil); err != nil {
					t.Fatal(err)
				}
				if err := c.diverge(t, target); err != nil {
					t.Fatal(err)
				}
			}
			addAt(t, db, "b", 5)
			refused(t, target, staging)
		})
	}

	// A commit to the target while the objects are copied: the promotion is
	// refused when it would replace the repo object, and the commit stays.
	staging, db := stagedGrid(t)
	addAt(t, db, "a", 3)
	target := &hooked{Memory: storage.NewMemory(nil)}
	if _, err := Promote(ctx, target, staging, nil); err != nil {
		t.Fatal(err)
	}
	addAt(t, db, "b", 5)
	var once sync.Once
	var own icechunk.SnapshotID
	var ownErr error
	target.before = func(key string) error {
		if strings.HasPrefix(key, "snapshots/") {
			once.Do(func() {
				tdb, err := Open(ctx, target.Memory, nil)
				if err != nil {
					ownErr = err
					return
				}
				own, ownErr = add(tdb, "own", 9)
			})
		}
		return nil
	}
	if _, err := Promote(ctx, target, staging, nil); !errors.Is(err, ErrDiverged) {
		t.Fatalf("promoted over a commit: %v", err)
	}
	if ownErr != nil {
		t.Fatal(ownErr)
	}
	if _, id := main(t, target.Memory); id != own {
		t.Errorf("main at %s, want the target's own commit %s", id, own)
	}
	if v := cell(t, target.Memory, icechunk.AtBranch("main")); v != 9 {
		t.Errorf("main: %g", v)
	}
}

// refused checks that promoting staging to the target fails with ErrDiverged,
// and leaves the target as it was.
func refused(t *testing.T, target, staging storage.Storage) {
	t.Helper()
	before := objects(t, target)
	if _, err := Promote(ctx, target, staging, nil); !errors.Is(err, ErrDiverged) {
		t.Errorf("promoted: %v", err)
	}
	if after := objects(t, target); !maps.EqualFunc(after, before, bytes.Equal) {
		t.Errorf("the target changed: %d objects, was %d", len(after), len(before))
	}
}

// recorded copies a repository that icechunk-python wrote, in
// consistency/testdata/flags, to a directory of its own.
func recorded(t *testing.T, name string) storage.Storage {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("consistency", "testdata", "flags", name))); err != nil {
		t.Fatal(err)
	}
	return storage.NewLocal(dir)
}

func TestPromoteRefusesChangedSettings(t *testing.T) {
	// The config changed in staging after it was copied from the target.
	staging, db := stagedGrid(t)
	addAt(t, db, "a", 3)
	target := storage.NewMemory(nil)
	if _, err := Promote(ctx, target, staging, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Repository().SetManifestSplitting(ctx, nil); err != nil {
		t.Fatal(err)
	}
	addAt(t, db, "b", 5)
	refused(t, target, staging)

	// An empty target takes staging's config.
	empty := storage.NewMemory(nil)
	if _, err := Promote(ctx, empty, staging, nil); err != nil {
		t.Fatal(err)
	}
	holds(t, empty, staging)

	// icechunk-python disabled create_tag in a copy of the target: in
	// staging, or on the target, as the copy is promoted the other way.
	refused(t, recorded(t, "target"), recorded(t, "staging"))
	refused(t, recorded(t, "staging"), recorded(t, "target"))

	// An empty target takes staging's flags.
	empty = storage.NewMemory(nil)
	if _, err := Promote(ctx, empty, recorded(t, "staging"), nil); err != nil {
		t.Fatal(err)
	}
	r, err := icechunk.Open(ctx, empty, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.LookupBranch(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.CreateTag(ctx, "v2026.12", id); !errors.Is(err, icechunk.ErrFeatureDisabled) {
		t.Errorf("a tag on the promoted target: %v", err)
	}
}
