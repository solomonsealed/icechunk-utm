package glo30

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

func writeDownloads(t *testing.T, data map[string][]byte) string {
	t.Helper()
	// Exercise path separators and the external-drive style directory name.
	root := filepath.Join(t.TempDir(), "My Book", "tiles")
	for key, body := range data {
		path := filepath.Join(root, filepath.FromSlash(key))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestLocalRouterVerification(t *testing.T) {
	one, first := realFixture(t, testRecord(-86, 0))
	two, second := realFixture(t, testRecord(-86, 2))
	data := map[string][]byte{first.Key: one, second.Key: two}
	c := testCatalog(t, first, second)
	d := downloadsFor(t, c, data)
	root := writeDownloads(t, data)
	firstWindow := windowAt(t, space.UPSSouth, 0.5, -85.5, 4)
	secondWindow := windowAt(t, space.UPSSouth, 2.5, -85.5, 4)
	opts := &LocalOptions{CacheTiles: 1, MaxOpenFiles: 1, MaxWindows: 2}
	open := func(o *LocalOptions) *LocalRouter {
		t.Helper()
		r, err := NewLocalRouter(t.Context(), c, d, root, o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	r := open(opts)
	if r.Directory() != root || r.Endpoint() != "" {
		t.Fatalf("wrong local source directory: %q", r.Directory())
	}
	if err := r.CheckFiles(t.Context()); err != nil || r.Stats() != (LocalStats{}) {
		t.Fatalf("preflight read TIFF data or failed: %+v, %v", r.Stats(), err)
	}
	if _, err := r.CoverageAt(t.Context(), space.M25); err != nil || r.Stats() != (LocalStats{}) {
		t.Fatalf("coverage read TIFF data or failed: %+v, %v", r.Stats(), err)
	}

	// Two simultaneous leases of the same tile share a single streamed
	// verification and one raster, even with one open-file slot.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	rasters := make(chan *source.Raster, 2)
	for range 2 {
		wg.Go(func() {
			errs <- r.WithWindow(t.Context(), firstWindow, func(ts []TileRaster) error {
				if len(ts) != 1 || ts[0].Key != first.Key {
					return fmt.Errorf("unexpected local tile selection")
				}
				rasters <- ts[0].Raster
				return nil
			})
		})
	}
	wg.Wait()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if a, b := <-rasters, <-rasters; a != b {
		t.Fatal("concurrent metadata open did not share its raster")
	}
	if s := r.Stats(); s.VerifiedTiles != 1 || s.VerifyBytes != uint64(len(one)) || s.VerifiedBytes != uint64(len(one)) || s.RangeReads == 0 {
		t.Fatalf("wrong first verification stats: %+v", s)
	}
	visit := func(ts []TileRaster) error {
		if len(ts) != 1 {
			return fmt.Errorf("expected one raster")
		}
		return nil
	}
	for _, w := range []space.Window{secondWindow, firstWindow, secondWindow, firstWindow} {
		if err := r.WithWindow(t.Context(), w, visit); err != nil {
			t.Fatal(err)
		}
	}
	if s := r.Stats(); s.VerifiedTiles != 2 || s.VerifyBytes != d.SourceBytes() || s.VerifiedBytes != d.SourceBytes() || r.lru.Len() != 1 {
		t.Fatalf("cache eviction repeated a file hash: %+v, cache %d", s, r.lru.Len())
	}
	got, valid := make([]float64, firstWindow.Len()), make([]bool, firstWindow.Len())
	before := r.Stats()
	if err := r.Fill(t.Context(), firstWindow, got, valid); err != nil {
		t.Fatal(err)
	}
	for i := range got {
		if !valid[i] || !(got[i] > 100 && got[i] < 140) {
			t.Fatalf("unexpected local COG sample %d = %g/%t", i, got[i], valid[i])
		}
	}
	if s := r.Stats(); s.RangeReads <= before.RangeReads || s.VerifyBytes != before.VerifyBytes {
		t.Fatalf("expected local data ranges without repeated hash: %+v, before %+v", s, before)
	}

	// File reads use typed end-of-file errors, rather than allocating or
	// returning a truncated guessed prefix. A canceled descriptor wait
	// reserves no range data.
	store := &localTileStore{files: r.files, tile: Tile{Key: first.Key, Size: int64(len(one))}}
	before = r.Stats()
	_, ok, err := store.Get(t.Context(), first.Key, zarr.ByteRange{Offset: int64(len(one)), Length: 1})
	var outOfRange *zarr.RangeError
	if !ok || !errors.As(err, &outOfRange) || outOfRange.Size != int64(len(one)) || r.Stats() != before {
		t.Fatalf("unexpected local EOF behavior: %t, %v", ok, err)
	}
	r.files.slots <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	_, _, err = store.Get(ctx, first.Key, zarr.ByteRange{Offset: 0, Length: 8})
	cancel()
	<-r.files.slots
	if !errors.Is(err, context.DeadlineExceeded) || r.Stats() != before {
		t.Fatalf("descriptor wait ignored cancellation: %v, %+v", err, r.Stats())
	}

	// Verification and read caps are reserved before reading anything.
	tooSmall := *opts
	tooSmall.MaxVerifyBytes = uint64(len(one) - 1)
	limited := open(&tooSmall)
	if err := limited.WithWindow(t.Context(), firstWindow, visit); err == nil || !strings.Contains(err.Error(), "verification byte budget") || limited.Stats() != (LocalStats{}) {
		t.Fatalf("verification overspent budget: %v, %+v", err, limited.Stats())
	}
	tooSmall = *opts
	tooSmall.MaxRangeBytes = 1
	limited = open(&tooSmall)
	if err := limited.WithWindow(t.Context(), firstWindow, visit); err == nil || !strings.Contains(err.Error(), "range read budget") || limited.Stats().RangeReads != 0 || limited.Stats().VerifiedTiles != 1 {
		t.Fatalf("range overspent budget: %v, %+v", err, limited.Stats())
	}
	tooSmall = *opts
	tooSmall.MaxRangeReads = 1
	limited = open(&tooSmall)
	if err := limited.Fill(t.Context(), firstWindow, got, valid); err == nil || !strings.Contains(err.Error(), "range read budget") || limited.Stats().RangeReads != 1 {
		t.Fatalf("range operation count overspent budget: %v, %+v", err, limited.Stats())
	}

	// An ordinary same-length modification of a previously verified tile
	// is detected even when the metadata is cached. Restoring exact bytes
	// permits a fresh process/router to verify the manifest anew.
	path := filepath.Join(root, filepath.FromSlash(first.Key))
	bad := bytes.Clone(one)
	bad[len(bad)-1] ^= 1
	if err := os.WriteFile(path, bad, 0600); err != nil {
		t.Fatal(err)
	}
	changed := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatal(err)
	}
	if err := r.WithWindow(t.Context(), firstWindow, visit); err == nil || !strings.Contains(err.Error(), "changed during this ingest") ||
		!strings.Contains(err.Error(), "modification time") {
		t.Fatalf("missing modification time diagnosis for cached raster: %v", err)
	}
	badRouter := open(opts)
	if err := badRouter.CheckFiles(t.Context()); err != nil {
		t.Fatal("size-only preflight should leave SHA-256 verification lazy", err)
	}
	if err := badRouter.WithWindow(t.Context(), firstWindow, visit); err == nil || !strings.Contains(err.Error(), "SHA-256") || badRouter.Stats().VerifiedTiles != 0 {
		t.Fatalf("new router accepted same-size wrong bytes: %v, %+v", err, badRouter.Stats())
	}
	if err := os.WriteFile(path, one, 0600); err != nil {
		t.Fatal(err)
	}
	if err := badRouter.WithWindow(t.Context(), firstWindow, visit); err != nil || badRouter.Stats().VerifiedTiles != 1 {
		t.Fatalf("failed hash poisoned the retry: %v, %+v", err, badRouter.Stats())
	}

	// A new attempt hashes the file again. Even a metadata-only lease
	// checks for changes on its way out.
	fresh := open(opts)
	if err := fresh.WithWindow(t.Context(), firstWindow, func([]TileRaster) error {
		if s := fresh.Stats(); s.VerifiedTiles != 1 || s.VerifyBytes != uint64(len(one)) {
			t.Fatalf("retry skipped verification: %+v", s)
		}
		return os.Chtimes(path, changed, changed)
	}); err == nil || !strings.Contains(err.Error(), "modification time") {
		t.Fatalf("post-lease identity check missed modification: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := fresh.CheckFiles(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file accepted by preflight: %v", err)
	}
	if err := os.WriteFile(path, one[:len(one)-1], 0600); err != nil {
		t.Fatal(err)
	}
	if err := fresh.CheckFiles(t.Context()); err == nil ||
		!strings.Contains(err.Error(), fmt.Sprintf("%d bytes, expected %d", len(one)-1, len(one))) {
		t.Fatalf("missing size diagnosis at preflight: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// The confined root must not follow an escaping symlink. exFAT does
	// not support such links, but other local filesystems do.
	outside := filepath.Join(t.TempDir(), "outside.tif")
	if err := os.WriteFile(outside, one, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err == nil {
		if err := fresh.CheckFiles(t.Context()); err == nil {
			t.Fatal("accepted escaping source path")
		}
	}
}

// lateContext ends when done says so, which stands for a caller that gives up at
// a certain point.
type lateContext struct {
	context.Context
	done  func() bool
	ended atomic.Bool
}

func (c *lateContext) Err() error {
	if c.ended.Load() || c.done() {
		c.ended.Store(true)
		return context.Canceled
	}
	return nil
}

// A caller that gives up while it verifies a tile leaves the budget as it was.
// In a full plan the budget covers each tile once, and the next caller has to
// hash the tile from the start.
func TestLocalRouterAbandonedVerification(t *testing.T) {
	body, rec := realFixture(t, testRecord(-86, 0))
	size := uint64(len(body))
	data := map[string][]byte{rec.Key: body}
	c := testCatalog(t, rec)
	r, err := NewLocalRouter(t.Context(), c, downloadsFor(t, c, data), writeDownloads(t, data), &LocalOptions{MaxVerifyBytes: size})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	window := windowAt(t, space.UPSSouth, 0.5, -85.5, 4)
	visit := func([]TileRaster) error { return nil }
	hashing := &lateContext{Context: t.Context(), done: func() bool { return r.Stats().VerifyBytes > 0 }}
	if err := r.WithWindow(hashing, window, visit); !errors.Is(err, context.Canceled) || r.Stats() != (LocalStats{}) {
		t.Fatalf("a caller that gave up: %v, %+v", err, r.Stats())
	}
	if err := r.WithWindow(t.Context(), window, visit); err != nil || r.Stats().VerifyBytes != size {
		t.Fatalf("the next caller: %v, %+v", err, r.Stats())
	}
}

// exFAT and FAT store no inode numbers, so Linux can give a tile that nobody
// touched another one. Renaming a copy over the tile does the same. Its bytes
// decide whether the ingest goes on.
func TestLocalRouterRenumberedTile(t *testing.T) {
	body, rec := realFixture(t, testRecord(-86, 0))
	size := uint64(len(body))
	data := map[string][]byte{rec.Key: body}
	c := testCatalog(t, rec)
	d := downloadsFor(t, c, data)
	root := writeDownloads(t, data)
	path := filepath.Join(root, filepath.FromSlash(rec.Key))
	verified, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	replace := func(data []byte) {
		t.Helper()
		if err := errors.Join(os.WriteFile(path+".new", data, 0600),
			os.Chtimes(path+".new", verified.ModTime(), verified.ModTime()),
			os.Rename(path+".new", path)); err != nil {
			t.Fatal(err)
		}
	}
	// As in a full plan, the verification budget covers the tile just once.
	open := func(rangeBytes uint64) *LocalRouter {
		t.Helper()
		r, err := NewLocalRouter(t.Context(), c, d, root, &LocalOptions{MaxWindows: 8, MaxVerifyBytes: size, MaxRangeBytes: rangeBytes})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	window := windowAt(t, space.UPSSouth, 0.5, -85.5, 4)
	lease := func(r *LocalRouter) error {
		return r.WithWindow(t.Context(), window, func([]TileRaster) error { return nil })
	}
	read := func(r *LocalRouter) error {
		store := &localTileStore{files: r.files, tile: Tile{Key: rec.Key, Size: int64(size)}}
		_, _, err := store.Get(t.Context(), rec.Key, zarr.ByteRange{Offset: 0, Length: 8})
		return err
	}
	r := open(0)
	if err := lease(r); err != nil {
		t.Fatal(err)
	}

	// Simultaneous leases share one hash. It counts as one range read, and
	// the new identity is kept.
	want := r.Stats()
	replace(body)
	want.RangeReads++
	want.RangeBytes += size
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range cap(errs) {
		wg.Go(func() { errs <- lease(r) })
	}
	wg.Wait()
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Fatalf("lease of a renumbered tile: %v", err)
		}
	}
	if err := lease(r); err != nil || r.Stats() != want {
		t.Fatalf("leases of a renumbered tile: %+v, want %+v (%v)", r.Stats(), want, err)
	}
	replace(body)
	want.RangeReads += 2
	want.RangeBytes += size + 8
	if err := read(r); err != nil || r.Stats() != want {
		t.Fatalf("range of a renumbered tile: %+v, want %+v (%v)", r.Stats(), want, err)
	}

	// Other bytes of the same size and time are refused by both checks, and
	// don't stay refused once the tile is back.
	bad := bytes.Clone(body)
	bad[len(bad)-1] ^= 1
	replace(bad)
	if err := lease(r); err == nil || !strings.Contains(err.Error(), "changed during this ingest (path check, file identity, SHA-256)") {
		t.Fatalf("lease of a replaced tile: %v", err)
	}
	if err := read(r); err == nil || !strings.Contains(err.Error(), "changed during this ingest (range open, file identity, SHA-256)") {
		t.Fatalf("range of a replaced tile: %v", err)
	}
	replace(body)
	if err := errors.Join(lease(r), read(r)); err != nil {
		t.Fatalf("restored tile: %v", err)
	}

	// The second hash is reserved like any other read.
	limited := open(size)
	if err := lease(limited); err != nil {
		t.Fatal(err)
	}
	want = limited.Stats()
	replace(body)
	if err := lease(limited); err == nil || !strings.Contains(err.Error(), "range read budget") || limited.Stats() != want {
		t.Fatalf("second hash overspent the range budget: %+v, want %+v (%v)", limited.Stats(), want, err)
	}
}
