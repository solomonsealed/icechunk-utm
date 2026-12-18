package glo30

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/space"
)

// The actual local-file source and the mixed-band sampler are exercised by
// the normal sparse per-zone transaction path, with the download manifest
// included in the lock. The fixture uses full public tile shapes and the
// boundary between 5-arcsecond and 3-arcsecond longitude spacing at 80° S.
func TestLocalCatalogIngest(t *testing.T) {
	southRec, northRec := testRecord(-81, 0), testRecord(-80, 0)
	south, southRec := writeFixture(t, southRec, planeTile{Tile{Lat: -81, Lon: 0}})
	north, northRec := writeFixture(t, northRec, planeTile{Tile{Lat: -80, Lon: 0}})
	catalog := testCatalog(t, southRec, northRec)
	data := map[string][]byte{southRec.Key: south, northRec.Key: north}
	downloads := downloadsFor(t, catalog, data)
	root := writeDownloads(t, data)
	clip := space.Box{West: 0.47, East: 0.53, South: -80.005, North: -79.995}
	zones := []space.Zone{31, space.UPSSouth}
	newSource := func() (*LocalRouter, *proofSource) {
		r, err := NewLocalRouter(t.Context(), catalog, downloads, root, &LocalOptions{CacheTiles: 1, MaxOpenFiles: 1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		if err := r.CheckFiles(t.Context()); err != nil {
			t.Fatal(err)
		}
		return r, &proofSource{Router: r.Router, box: clip, fills: map[space.Zone]int{}}
	}
	ctx := t.Context()
	st := storage.NewLocal(t.TempDir())
	db, err := utmdb.Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", Native: space.M25,
		SpatialChunk: 250, VerticalDatum: "EGM2008", Zones: zones}); err != nil {
		t.Fatal(err)
	}
	before, err := db.Repository().LookupBranch(ctx, db.Branch)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := json.Marshal(struct {
		Catalog, Downloads, Directory, Kernel, Vertical string
		GridVersion, ChunkCells                         int
		Native                                          string
		Clip                                            space.Box
		Zones                                           []space.Zone
	}{catalog.SHA256(), downloads.SHA256(), root, "mixed-latitude-bilinear", "EGM2008", space.GridVersion, 250, "25m", clip, zones})
	if err != nil {
		t.Fatal(err)
	}
	const tag = "ingest/glo30-local-files/test"
	opts := &utmdb.IngestOptions{Source: "glo30-local-files", Lock: lock, Zones: zones, Tag: tag}
	local, cut := newSource()
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	cut.stop = cancel
	patch := utmdb.Patch{Layer: "dem", Source: cut}
	res, err := db.Ingest(canceled, patch, opts)
	if !errors.Is(err, context.Canceled) || res == nil || len(res.Snapshots) != 1 || res.Chunks[31] == 0 || cut.fills[space.UPSSouth] != 1 || res.Tag != "" {
		t.Fatalf("interrupted local ingest %+v, fills %v, err %v", res, cut.fills, err)
	}
	first := res.Snapshots[31]
	if s := local.Stats(); s.VerifiedTiles != 2 || s.VerifiedBytes != downloads.SourceBytes() || s.VerifyBytes != downloads.SourceBytes() {
		t.Fatalf("first zone did not verify its two tiles exactly once: %+v", s)
	}
	t.Logf("interrupted local ingest after UTM zone commit: %+v", local.Stats())
	if err := local.Close(); err != nil {
		t.Fatal(err)
	}
	key := utmdb.LockKey(opts.Source, fmt.Sprintf("%x", sha256.Sum256(lock)))
	if got, err := st.Get(ctx, key, nil); err != nil || !bytes.Equal(got, lock) {
		t.Fatalf("persisted catalog/downloads lock differs: %v", err)
	}
	checkPartial := func() {
		t.Helper()
		if tip, err := db.Repository().LookupBranch(ctx, db.Branch); err != nil || tip != first {
			t.Fatalf("pending zone changed branch tip: %v, %v", tip, err)
		}
		if tags, err := db.Repository().ListTags(ctx); err != nil || len(tags) != 0 {
			t.Fatalf("incomplete ingest has tag: %v, %v", tags, err)
		}
	}
	checkPartial()

	// A same-size edit between processes passes a size-only preflight but
	// must fail the manifest hash before the pending zone can commit.
	path := filepath.Join(root, filepath.FromSlash(northRec.Key))
	bad := bytes.Clone(north)
	bad[len(bad)-1] ^= 1
	if err := os.WriteFile(path, bad, 0600); err != nil {
		t.Fatal(err)
	}
	db, err = utmdb.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	failed, broken := newSource()
	patch.Source = broken
	res, err = db.Ingest(ctx, patch, opts)
	if err == nil || !strings.Contains(err.Error(), "SHA-256") || res == nil || broken.fills[31] != 0 || len(res.Snapshots) != 0 || res.Tag != "" {
		t.Fatalf("pending zone accepted modified download: %+v, %v, fills %v", res, err, broken.fills)
	}
	checkPartial()
	if err := failed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, north, 0600); err != nil {
		t.Fatal(err)
	}

	local, resume := newSource()
	patch.Source = resume
	res, err = db.Ingest(ctx, patch, opts)
	if err != nil || !slices.Equal(res.Skipped, []space.Zone{31}) || resume.fills[31] != 0 || len(res.Snapshots) != 1 ||
		res.Chunks[space.UPSSouth] == 0 || res.Tag != tag || res.Tagged != res.Snapshots[space.UPSSouth] {
		t.Fatalf("resumed local ingest %+v, fills %v, err %v", res, resume.fills, err)
	}
	stats := local.Stats()
	if stats.VerifiedTiles != 2 || stats.VerifyBytes != downloads.SourceBytes() || stats.VerifiedBytes != downloads.SourceBytes() {
		t.Fatalf("resume repeatedly hashed an asset: %+v", stats)
	}
	second := res.Tagged
	var history []icechunk.SnapshotID
	for s, err := range db.Repository().Ancestry(ctx, icechunk.AtTag(tag)) {
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, s.ID)
		if s.ID == before {
			break
		}
	}
	if !slices.Equal(history, []icechunk.SnapshotID{second, first, before}) {
		t.Fatalf("expected one commit per zone: %v", history)
	}
	res, err = db.Ingest(ctx, patch, opts)
	if err != nil || !slices.Equal(res.Skipped, zones) || len(res.Snapshots) != 0 || res.Tagged != second || local.Stats() != stats {
		t.Fatalf("idempotent repeat read files or committed data: %+v, %v", res, err)
	}
	reader, err := db.Reader(ctx, icechunk.AtTag(tag))
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range zones {
		w := windowAt(t, z, 0.5, -80, 12)
		piece, err := reader.ReadWindow(ctx, "dem", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		g := w.Grid()
		var maxDiff float64
		for i, v := range piece.Float64s() {
			x, y := g.Centre(i/int(w.Cols), i%int(w.Cols))
			lon, lat, err := g.CRS.Inverse(x, y)
			if err != nil || math.IsNaN(v) {
				t.Fatalf("zone %s missing cell %d: %v, %g", z, i, err, v)
			}
			maxDiff = max(maxDiff, math.Abs(v-plane(lon, lat)))
		}
		if !(maxDiff <= 0.02) {
			t.Fatalf("zone %s maximum plane deviation %g m", z, maxDiff)
		}
		t.Logf("pinned local mixed-band zone %s: %d cells, maximum difference %.6f m", z, w.Len(), maxDiff)
	}
	t.Logf("resumed local ingest: %+v", stats)
}
