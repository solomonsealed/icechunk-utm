package main

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

func TestLocalMosaicReport(t *testing.T) {
	ctx := t.Context()
	fixtures := filepath.Join("..", "..", "consistency", "testdata", "copernicus-mosaic")
	raw, err := os.ReadFile(filepath.Join(fixtures, "lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		Tiles      []source.LockedCOG `json:"tiles"`
		ChunkCells uint64             `json:"chunk_cells"`
	}
	if err := json.Unmarshal(raw, &lock); err != nil {
		t.Fatal(err)
	}
	src, err := source.OpenLocalCOGMosaic(ctx, fixtures, lock.Tiles, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	db, err := utmdb.Create(ctx, storage.NewLocal(root), nil)
	if err != nil {
		t.Fatal(err)
	}
	zones := []space.Zone{34, 35}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", Native: space.M25, SpatialChunk: lock.ChunkCells, VerticalDatum: "EGM2008", Zones: zones}); err != nil {
		t.Fatal(err)
	}
	native, err := db.Ingest(ctx, utmdb.Patch{Layer: "dem", Source: src}, &utmdb.IngestOptions{Source: "copernicus-mosaic", Lock: raw, Zones: zones, Tag: "native"})
	if err != nil {
		t.Fatal(err)
	}
	final, err := db.RebuildOverviews(ctx, "dem", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Repository().CreateTag(ctx, "final", final.Snapshot); err != nil {
		t.Fatal(err)
	}
	r, err := inspect(ctx, root, "tag:native", final.Snapshot.String(), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.FullGrid || len(r.MissingZones) != 60 || !slices.Equal(r.Lock.CommittedZones, []string{"34", "35"}) || r.Lock.SHA256 != sha(raw) || len(r.History.IngestCommits) != 2 || r.Native.Chunks.StoredChunks != uint64(native.Chunks[34]+native.Chunks[35]) || r.Final.Chunks.StoredChunks <= r.Native.Chunks.StoredChunks || len(r.Samples) != 10 || r.Native.ManifestObjects.Objects == 0 || r.Final.NativeObjects.Objects == 0 {
		t.Fatalf("wrong completed report: %+v", r)
	}
	if r.Retained.Files.Bytes != r.Retained.Objects.Bytes || !slices.Contains(r.Retained.ExcludedLocks, fsLock) {
		t.Fatalf("wrong retained files: %+v", r.Retained)
	}
	for _, sample := range r.Samples {
		if sample.Snapshot != final.Snapshot.String() || sample.Rows > 16 || sample.Cols > 16 || !validSHA(sample.StoredSHA256) {
			t.Fatalf("wrong sample: %+v", sample)
		}
	}
	t.Logf("native: %+v, manifests %+v; final: %+v, manifests %+v; retained %+v", r.Native.Chunks, r.Native.ManifestObjects, r.Final.Chunks, r.Final.ManifestObjects, r.Retained)
	reader, err := db.Reader(ctx, icechunk.AtSnapshot(final.Snapshot))
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range zones {
		w, actual, err := populatedSample(ctx, reader, z, r.Final.Zones[int(z)-1].Levels[0], lock.ChunkCells)
		if err != nil {
			t.Fatal(err)
		}
		if w.Rows > 16 || w.Cols > 16 || !slices.ContainsFunc(actual, func(v float64) bool { return !math.IsNaN(v) }) {
			t.Fatalf("populated sample did not contain an elevation: %+v", w)
		}
	}
	args := []string{"-repo", root, "-native", "native", "-final", "final", "-metadata-only"}
	var output bytes.Buffer
	if err := run(ctx, args, &output, io.Discard); err == nil {
		t.Fatal("accepted a partial layout by default")
	}
	output.Reset()
	if err := run(ctx, append(args, "-allow-partial"), &output, io.Discard); err != nil || !json.Valid(output.Bytes()) {
		t.Fatalf("partial report failed: %v", err)
	}
	if _, err := inspect(ctx, root, "final", "native", true, nil); err == nil {
		t.Fatal("accepted reversed ancestry")
	}
	if _, err := inspect(ctx, root, "main", "final", true, nil); err == nil {
		t.Fatal("accepted a mutable branch")
	}
	session, err := db.Repository().ReadonlySession(ctx, icechunk.AtTag("final"))
	if err != nil {
		t.Fatal(err)
	}
	var chunkKey string
	for entry, err := range session.ChunkRefs(ctx, nodePath(34, space.M25)) {
		if err != nil {
			t.Fatal(err)
		}
		if entry.Ref.Kind == icechunk.NativeChunk {
			chunkKey = "chunks/" + entry.Ref.ID.String()
			break
		}
	}
	files, err := session.Snapshot().ManifestFiles()
	if err != nil || len(files) == 0 || chunkKey == "" {
		t.Fatalf("missing fixture refs: %v", err)
	}
	for _, key := range []string{chunkKey, "manifests/" + files[0].ID.String(), "snapshots/" + final.Snapshot.String(), r.Lock.Key} {
		t.Run(key, func(t *testing.T) {
			path := filepath.Join(root, key)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
			}()
			if _, err := inspect(ctx, root, "native", "final", true, nil); err == nil {
				t.Fatal("accepted missing object")
			}
		})
	}
	key := filepath.Join(root, "manifests", files[0].ID.String())
	original, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, make([]byte, len(original)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(ctx, root, "native", "final", true, nil); err == nil {
		t.Fatal("accepted malformed manifest with its original length")
	}
}

func TestFullCatalogCompletionEvidence(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	var zones []string
	var candidates []candidateZone
	for _, z := range space.Zones() {
		zones = append(zones, z.String())
		counts := map[string]uint64{}
		for _, lv := range levels {
			counts[lv.String()] = 0
			if z == 31 {
				counts[lv.String()] = 1
			}
		}
		candidates = append(candidates, candidateZone{Zone: z.String(), Levels: counts})
	}
	p := struct {
		Version string       `json:"version"`
		Zones   []string     `json:"zones"`
		Full    fullPlanInfo `json:"full_catalog"`
	}{"glo30-downloaded-catalog-v1", []string{"31"}, fullPlanInfo{CatalogSHA: strings.Repeat("a", 64), DownloadsSHA: strings.Repeat("b", 64), CatalogBytes: 100, DownloadsBytes: 100, ChunkCells: 250, Tiles: 1, SourceBytes: 1000, LayerZones: zones, Candidates: candidates}}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha(raw)
	db, err := utmdb.Create(ctx, storage.NewLocal(root), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", Native: space.M25, SpatialChunk: 250, VerticalDatum: "EGM2008", Provenance: map[string]any{"glo30_plan_sha256": hash}}); err != nil {
		t.Fatal(err)
	}
	base, err := db.Repository().LookupBranch(ctx, db.Branch)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, planFile), raw, 0600); err != nil {
		t.Fatal(err)
	}
	// A catalog candidate can prove entirely nodata. A successful empty zone
	// still records its native source lock and both overview checkpoints.
	src := source.Func{Box: space.Box{West: 3, East: 3.001, South: 1, North: 1.001}, Vertical: "EGM2008", At: func(_, _ float64) (float64, bool) { return 0, false }}
	tag := "ingest/copernicus-glo30/" + hash
	native, err := db.Ingest(ctx, utmdb.Patch{Layer: "dem", Source: src}, &utmdb.IngestOptions{Source: "copernicus-glo30", Lock: raw, Zones: []space.Zone{31}, Tag: tag})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := native.Snapshots[31]; !ok || native.Chunks[31] != 0 {
		t.Fatalf("expected committed empty zone: %+v", native)
	}
	commit := func(message, key, value string) icechunk.SnapshotID {
		t.Helper()
		s, err := db.Repository().WritableSession(ctx, db.Branch)
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.Commit(ctx, message, &icechunk.CommitOptions{AllowEmpty: true, Metadata: map[string]any{"utm:overviews_of": "dem", "utm:overviews_base": native.Tagged.String(), "utm:overviews_since": base.String(), key: value}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	checkpoint := commit("overviews of dem, zone 31: 0 chunks", "utm:overviews_zone", "31")
	disk, err := collectInventory(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyHistory(ctx, db.Repository(), disk, native.Tagged, checkpoint, lockReport{Source: "copernicus-glo30", SHA256: hash, CommittedZones: []string{"31"}, FullCatalog: &p.Full}, snapshotReport{Zones: []zoneReport{{Zone: "31", Ingest: &zoneState{Source: "copernicus-glo30"}}}}); err == nil || !strings.Contains(err.Error(), "completion marker") {
		t.Fatalf("accepted missing final completion checkpoint: %v", err)
	}
	final := commit("complete overviews of dem", "utm:overviews_complete", hash)
	if err := db.Repository().CreateTag(ctx, "overview/copernicus-glo30/"+hash, final); err != nil {
		t.Fatal(err)
	}
	r, err := inspect(ctx, root, tag, final.String(), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r.FullGrid || !r.History.OverviewComplete || !r.History.RunnerTagsMatch || len(r.Final.Zones) != 62 || len(r.Final.EmptyNativeZones) != 62 || len(r.Final.MissingIngestStates) != 61 || r.Lock.FullCatalog.CatalogSHA != p.Full.CatalogSHA {
		t.Fatalf("wrong full completion evidence: %+v", r)
	}
	args := []string{"-repo", root, "-native", tag, "-final", final.String(), "-metadata-only", "-catalog-sha256"}
	if err := run(ctx, append(args, p.Full.CatalogSHA), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, append(args, p.Full.DownloadsSHA), io.Discard, io.Discard); err == nil {
		t.Fatal("accepted wrong expected catalog digest")
	}
}

// An overview chunk may be missing above a stored chunk that has too few valid
// cells for a mean, and only there.
func TestSparseOverview(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := utmdb.Create(ctx, storage.NewLocal(root), nil)
	if err != nil {
		t.Fatal(err)
	}
	zones := []space.Zone{32}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", Native: space.M25, SpatialChunk: 250, VerticalDatum: "EGM2008", Zones: zones}); err != nil {
		t.Fatal(err)
	}
	// A single cell at 9°E, and a square 1.1 km wide at 9.5°E.
	l := space.Layout{Zone: 32, Level: space.M25}
	x, y, err := l.Zone.CRS().Forward(9, 47)
	if err != nil {
		t.Fatal(err)
	}
	row, col, _ := l.CellOf(x, y)
	x, y = l.CellCentre(row, col)
	lon, lat, err := l.Zone.CRS().Inverse(x, y)
	if err != nil {
		t.Fatal(err)
	}
	src := source.Func{Vertical: "EGM2008", Box: space.Box{West: 8.99, South: 46.99, East: 9.52, North: 47.02}, At: func(e, n float64) (float64, bool) {
		return 100, math.Abs(e-lon) < 1e-5 && math.Abs(n-lat) < 1e-5 || e > 9.5 && e < 9.515 && n > 47 && n < 47.01
	}}
	native, err := db.Ingest(ctx, utmdb.Patch{Layer: "dem", Source: src}, &utmdb.IngestOptions{Source: "sparse", Lock: []byte(`{}`), Zones: zones, Tag: "native"})
	if err != nil {
		t.Fatal(err)
	}
	const refused = "incomplete overview chunk coverage"
	if _, err := inspect(ctx, root, "native", native.Tagged.String(), true, nil); err == nil || !strings.Contains(err.Error(), refused) {
		t.Errorf("a repository without overviews: %v", err)
	}
	final, err := db.RebuildOverviews(ctx, "dem", nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := inspect(ctx, root, "native", final.Snapshot.String(), true, nil)
	if err != nil {
		t.Fatalf("a complete repository is refused: %v", err)
	}
	stored := r.Final.Zones[31].Levels
	if stored[0].StoredChunks <= stored[1].StoredChunks || stored[1].StoredChunks == 0 {
		t.Fatalf("want a native chunk without an overview, and one with: %+v", stored)
	}
	// Without any one of its overview chunks the repository isn't complete.
	for _, lv := range space.M25.Overviews() {
		s, err := db.Repository().WritableSession(ctx, "main")
		if err != nil {
			t.Fatal(err)
		}
		for entry, err := range s.ChunkRefs(ctx, nodePath(32, lv)) {
			if err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteChunk(ctx, nodePath(32, lv), slices.Clone(entry.Coords)); err != nil {
				t.Fatal(err)
			}
			break
		}
		id, err := s.Commit(ctx, "lose a chunk", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inspect(ctx, root, "native", id.String(), true, nil); err == nil || !strings.Contains(err.Error(), refused+" at /32/dem/"+lv.String()) {
			t.Errorf("without a %s chunk: %v", lv, err)
		}
		if err := db.Repository().ResetBranch(ctx, "main", final.Snapshot); err != nil {
			t.Fatal(err)
		}
	}
}
