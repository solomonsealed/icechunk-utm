package glo30

import (
	"math"
	"os"
	"testing"
	"time"

	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/space"
)

// Use the full production 1000-cell polar chunk and the public COG block
// shape, with a complete local manifest of the quadrant's selected tiles.
// This opt-in stress test allows the entire byte budget of each local tile
// to be hashed only once despite repeated sampling pieces and LRU eviction.
func TestLocalPolarNativeChunk(t *testing.T) {
	if os.Getenv("UTM_GLO30_POLAR_TEST") == "" {
		t.Skip("set UTM_GLO30_POLAR_TEST=1 to run the full local-file polar chunk")
	}
	all := polarRecords()
	meta := testCatalog(t, all...)
	geometry, err := NewRouter(t.Context(), meta, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := space.Window{Zone: space.UPSSouth, Level: space.M25, Row: 80000, Col: 80000, Rows: 1000, Cols: 1000}
	candidates, err := geometry.Tiles(w)
	if err != nil || len(candidates) != 92 {
		t.Fatalf("expected 92 input tiles for the pole-adjacent chunk: %d, %v", len(candidates), err)
	}
	selected := make(map[string]bool)
	for _, tile := range candidates {
		selected[tile.Key] = true
	}
	var records []glo30catalog.Tile
	data := make(map[string][]byte)
	for _, rec := range all {
		if selected[rec.Key] {
			body, rec := writeFixtureBlock(t, rec, constantTile{}, 1024)
			records = append(records, rec)
			data[rec.Key] = body
		}
	}
	catalog := testCatalog(t, records...)
	downloads := downloadsFor(t, catalog, data)
	root := writeDownloads(t, data)
	r, err := NewLocalRouter(t.Context(), catalog, downloads, root, &LocalOptions{
		MaxWindows: 1, MaxOpenFiles: 2, MaxVerifyBytes: downloads.SourceBytes(), MaxRangeReads: 16384, MaxRangeBytes: 512 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.CheckFiles(t.Context()); err != nil || r.Stats() != (LocalStats{}) {
		t.Fatalf("local preflight read TIFFs or failed: %+v, %v", r.Stats(), err)
	}
	values, valid := make([]float64, w.Len()), make([]bool, w.Len())
	start := time.Now()
	if err := r.Fill(t.Context(), w, values, valid); err != nil {
		t.Fatalf("full local polar chunk: %v, stats %+v", err, r.Stats())
	}
	for i, value := range values {
		if !valid[i] || !(math.Abs(value-125) <= 1e-9) {
			t.Fatalf("polar cell %d = %g/%t, want 125", i, value, valid[i])
		}
	}
	stats := r.Stats()
	if stats.VerifiedTiles != downloads.Len() || stats.VerifiedBytes != downloads.SourceBytes() || stats.VerifyBytes != downloads.SourceBytes() {
		t.Fatalf("polar fill failed to verify each selected object exactly once: %+v", stats)
	}
	t.Logf("%d/%d local polar cells valid after %s; stats %+v", w.Len(), w.Len(), time.Since(start).Round(time.Millisecond), stats)
	// Sampling another window that reopens an evicted file must fit the
	// already exhausted verification budget without hashing the file again.
	near := space.Window{Zone: w.Zone, Level: w.Level, Row: w.Row, Col: w.Col, Rows: 1, Cols: 1}
	if err := r.Fill(t.Context(), near, values[:1], valid[:1]); err != nil || !valid[0] || math.Abs(values[0]-125) > 1e-9 || r.Stats().VerifyBytes != stats.VerifyBytes {
		t.Fatalf("reopened polar sample required another hash: %g/%t, %v, %+v", values[0], valid[0], err, r.Stats())
	}
}
