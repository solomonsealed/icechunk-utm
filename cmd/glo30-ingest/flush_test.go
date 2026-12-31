//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || illumos

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/space"
)

// A disk holds what a power cut leaves of a directory: the bytes that each
// file had when it was last synced, under the names that each directory had
// when it was last synced.
type disk struct {
	t     *testing.T
	root  string
	keys  []string // files that a later run looks for by name
	mu    sync.Mutex
	files map[uint64][]byte            // by inode
	names map[string]map[string]uint64 // by directory
	open  []*os.File                   // so that no inode number is used again
	seen  map[string]uint64            // the last file seen under each key
	cuts  []string                     // copies of the directory after a power cut
}

func inode(t *testing.T, path string) uint64 {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	} else if err != nil {
		t.Error(err)
		return 0
	}
	return uint64(st.Sys().(*syscall.Stat_t).Ino)
}

// watch makes every sync below root go to a disk of its own.
func watch(t *testing.T, root string, keys ...string) *disk {
	d := &disk{t: t, root: root, keys: keys, files: map[uint64][]byte{}, names: map[string]map[string]uint64{}, seen: map[string]uint64{}}
	syncFile = d.sync
	t.Cleanup(func() {
		syncFile = (*os.File).Sync
		for _, f := range d.open {
			f.Close()
		}
	})
	return d
}

func (d *disk) sync(f *os.File) error {
	path := f.Name()
	if path != d.root && !strings.HasPrefix(path, d.root+"/") {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cut()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		names := map[string]uint64{}
		for _, e := range entries {
			names[e.Name()] = inode(d.t, filepath.Join(path, e.Name()))
		}
		d.names[path] = names
		return nil
	}
	keep, err := os.Open(path)
	if err != nil {
		return err
	}
	d.open = append(d.open, keep)
	d.files[inode(d.t, path)], err = io.ReadAll(keep)
	return err
}

// cut ends the power when one of the keys has a new file. The disk writes what
// it wasn't asked to sync in any order it likes. The worst is that it has the
// new name already, and nothing else.
func (d *disk) cut() {
	for _, key := range d.keys {
		id := inode(d.t, filepath.Join(d.root, key))
		if id == d.seen[key] {
			continue
		}
		d.seen[key] = id
		names := maps.Clone(d.names)
		for path := filepath.Join(d.root, key); path != d.root; path = filepath.Dir(path) {
			dir := map[string]uint64{filepath.Base(path): inode(d.t, path)}
			for name, id := range names[filepath.Dir(path)] {
				if _, ok := dir[name]; !ok {
					dir[name] = id
				}
			}
			names[filepath.Dir(path)] = dir
		}
		to := filepath.Join(d.t.TempDir(), "world")
		d.leave(names, d.root, to)
		d.cuts = append(d.cuts, to)
	}
}

func (d *disk) leave(names map[string]map[string]uint64, dir, to string) {
	if err := os.Mkdir(to, 0700); err != nil {
		d.t.Error(err)
	}
	for name, id := range names[dir] {
		if st, err := os.Lstat(filepath.Join(dir, name)); err == nil && st.IsDir() {
			d.leave(names, filepath.Join(dir, name), filepath.Join(to, name))
		} else if err := os.WriteFile(filepath.Join(to, name), d.files[id], 0600); err != nil {
			d.t.Error(err)
		}
	}
}

// fixturePlan is the two-zone mosaic with its approved plan.
func fixturePlan(t *testing.T) (*ingestPlan, []byte, utmdb.Source) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixtures, "lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m localManifest
	if err := decodeJSON(data, &m); err != nil {
		t.Fatal(err)
	}
	caps := limits{InputBytes: 9011, Chunks: 100, OutputBytes: 16 << 20, Objects: 256, Timeout: 5 * time.Minute}
	src, err := openSource(t.Context(), fixtures, m, caps)
	if err != nil {
		t.Fatal(err)
	}
	p, err := buildPlan(t.Context(), src, m, digest(data), caps)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return p, lock, src
}

// storedChunks reads every chunk of the tip, and returns their digests.
func storedChunks(t *testing.T, root string) map[string]string {
	t.Helper()
	db, err := utmdb.Open(t.Context(), storage.NewLocal(root), nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := db.Repository().ReadonlySession(t.Context(), icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := s.Nodes()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, n := range nodes {
		if n.Array == nil {
			continue
		}
		for e, err := range s.ChunkRefs(t.Context(), n.Path) {
			if err != nil {
				t.Fatal(err)
			}
			b, _, err := s.GetChunk(t.Context(), n.Path, e.Coords)
			if err != nil {
				t.Fatal(err)
			}
			out[fmt.Sprint(n.Path, e.Coords)] = digest(b)
		}
	}
	return out
}

// Wherever the power is cut, a later run finds every file that repo names,
// skips the finished zones and completes the same repository.
func TestPowerCut(t *testing.T) {
	ctx := t.Context()
	p, lock, src := fixturePlan(t)
	root := filepath.Join(t.TempDir(), "world")
	d := watch(t, root, "repo", utmdb.LockKey(sourceName, digest(lock)))
	if _, err := executeLocal(ctx, root, p, lock, src); err != nil {
		t.Fatal(err)
	}
	want := storedChunks(t, root)
	var finished []int
	for i, cut := range d.cuts {
		// The README's step after an executor was stopped.
		if err := os.Remove(filepath.Join(cut, ".glo30-active")); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		h := history{}
		if db, err := utmdb.Open(ctx, storage.NewLocal(cut), nil); err == nil {
			if h, err = inspectHistory(ctx, db, p, digest(lock)); err != nil {
				t.Fatalf("cut %d: %v", i, err)
			}
			storedChunks(t, cut)
		} else if i > 0 || !errors.Is(err, icechunk.ErrRepositoryNotFound) {
			t.Fatalf("cut %d: %v", i, err)
		} // else the repository was only just created
		res, err := executeLocal(ctx, cut, p, lock, src)
		if err != nil {
			t.Fatalf("cut %d, after %d finished zones: %v", i, len(h.completed), err)
		}
		if res.Ingest != nil && len(res.Ingest.Skipped) != len(h.completed) {
			t.Errorf("cut %d: skipped %v of %d finished zones", i, res.Ingest.Skipped, len(h.completed))
		}
		if got := storedChunks(t, cut); !reflect.DeepEqual(got, want) {
			t.Errorf("cut %d: %d chunks differ from the %d of a run without a power cut", i, len(got), len(want))
		}
		finished = append(finished, len(h.completed))
	}
	// The repository, the grid, the layer, the lock, two zones, their tag, the
	// overviews and their tag.
	if !slices.Equal(finished, []int{0, 0, 0, 0, 1, 2, 2, 2, 2}) {
		t.Errorf("finished zones after each power cut: %v", finished)
	}
}

// The system reports a chunk that the disk refused only once. No commit may
// follow, and a run on a working disk completes the repository.
func TestRefusedChunk(t *testing.T) {
	ctx := t.Context()
	p, lock, src := fixturePlan(t)
	var mu sync.Mutex
	chunks := 0
	syncFile = func(f *os.File) error {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(f.Name(), "/chunks/") {
			if chunks++; chunks == 1 {
				return syscall.EIO
			}
		}
		return nil
	}
	defer func() { syncFile = (*os.File).Sync }()
	st, release, err := claimLocal(filepath.Join(t.TempDir(), "world"), lock, p.Limits)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := st.Put(ctx, "chunks/a", []byte("a"), nil); err != nil {
		t.Fatal(err) // the disk hasn't answered yet
	}
	for range 2 {
		if _, err := st.Put(ctx, "repo", []byte("names chunk a"), nil); !errors.Is(err, syscall.EIO) {
			t.Errorf("a commit after a refused chunk: %v", err)
		}
	}

	chunks = 0
	root := filepath.Join(t.TempDir(), "world")
	if _, err := executeLocal(ctx, root, p, lock, src); !errors.Is(err, syscall.EIO) {
		t.Fatalf("a run with a refused chunk: %v", err)
	}
	db, err := utmdb.Open(ctx, storage.NewLocal(root), nil)
	if err != nil {
		t.Fatal(err)
	}
	if h, err := inspectHistory(ctx, db, p, digest(lock)); err != nil || len(h.completed) != 0 {
		t.Fatalf("finished zones %v (%v)", h.completed, err)
	}
	if res, err := executeLocal(ctx, root, p, lock, src); err != nil || len(res.Ingest.Snapshots) != len(p.Zones) {
		t.Fatalf("resume: %+v, %v", res, err)
	}
}

// exFAT can lose the name repo when a power cut stops a commit.
func TestLostRepoFile(t *testing.T) {
	ctx := t.Context()
	p, lock, src := fixturePlan(t)
	root := filepath.Join(t.TempDir(), "world")
	if _, err := executeLocal(ctx, root, p, lock, src); err != nil {
		t.Fatal(err)
	}
	want := storedChunks(t, root)
	if err := os.Remove(filepath.Join(root, "repo")); err != nil {
		t.Fatal(err)
	}
	res, err := executeLocal(ctx, root, p, lock, src)
	if err != nil {
		t.Fatal(err)
	}
	// Only the last commit is gone, which set the overview tag.
	if !slices.Equal(res.Ingest.Skipped, []space.Zone{34, 35}) || res.Overview != nil || res.FinalTag == "" {
		t.Errorf("resume: %+v", res)
	}
	if got := storedChunks(t, root); !reflect.DeepEqual(got, want) {
		t.Errorf("%d chunks differ from the %d of before", len(got), len(want))
	}
}
