package glo30

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

func polarRecords() []glo30catalog.Tile {
	out := make([]glo30catalog.Tile, 0, 360)
	for lon := -180; lon < 180; lon++ {
		out = append(out, testRecord(-90, lon))
	}
	return out
}

func TestPolarChunkCandidates(t *testing.T) {
	c := testCatalog(t, polarRecords()...)
	r, err := NewRouter(t.Context(), c, &Options{MaxTilesPerWindow: 128})
	if err != nil {
		t.Fatal(err)
	}
	// The 2,000 km UPS false origin is exactly on a 1000-cell chunk
	// boundary at 25 m. Each adjacent chunk occupies one quadrant rather
	// than the entire longitude ring. Include the bilinear halo at each edge.
	for _, row := range []uint64{79000, 80000} {
		for _, col := range []uint64{79000, 80000} {
			w := space.Window{Zone: space.UPSSouth, Level: space.M25, Row: row, Col: col, Rows: 1000, Cols: 1000}
			got, err := r.Tiles(w)
			if err != nil || len(got) < 90 || len(got) > 94 {
				t.Fatalf("pole-adjacent native chunk %+v: %d candidates, %v", w, len(got), err)
			}
		}
	}
}

type constantTile struct{}

func (constantTile) Levels() []cog.Size { return nil }
func (constantTile) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	data := make([]byte, w.Width*w.Height*4)
	for i := range w.Width * w.Height {
		binary.LittleEndian.PutUint32(data[i*4:], math.Float32bits(125))
	}
	return &zarr.NDArray{Shape: []uint64{1, uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("float32"), Data: data}, nil
}

// Full-size, local-only performance and completeness check. Serve actual
// 3600x360 trimmed south-pole COGs with the public 1024-tile block size. This
// is heavier than the small default race fixtures: opt in when validating
// the production native chunk layout and decoded-block subdivision.
func TestPolarNativeChunk(t *testing.T) {
	if os.Getenv("UTM_GLO30_POLAR_TEST") == "" {
		t.Skip("set UTM_GLO30_POLAR_TEST=1 to run the full local polar chunk")
	}
	records := polarRecords()
	meta := testCatalog(t, records...)
	r, err := NewRouter(t.Context(), meta, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := space.Window{Zone: space.UPSSouth, Level: space.M25, Row: 80000, Col: 80000, Rows: 1000, Cols: 1000}
	candidates, err := r.Tiles(w)
	if err != nil || len(candidates) <= polarPieceTiles {
		t.Fatalf("test chunk must require subdivision: %d tiles, %v", len(candidates), err)
	}
	selected := make(map[string]bool)
	for _, t := range candidates {
		selected[t.Key] = true
	}
	served := make(map[string][]byte)
	start := time.Now()
	for i, rec := range records {
		if selected[rec.Key] {
			data, record := writeFixtureBlock(t, rec, constantTile{}, 1024)
			served[rec.Key], records[i] = data, record
		}
	}
	t.Logf("wrote %d actual-shape 1024-block local COGs in %s", len(served), time.Since(start).Round(time.Millisecond))
	catalog := testCatalog(t, records...)
	var requests, requestedBytes atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		key := strings.TrimPrefix(req.URL.Path, "/")
		span, ok := strings.CutPrefix(req.Header.Get("Range"), "bytes=")
		var first, last int64
		if !ok || req.Method != "GET" || req.Header.Get("If-Match") != `"catalog-tag"` {
			t.Error("expected a pinned byte range")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if n, err := fmt.Sscanf(span, "%d-%d", &first, &last); err != nil || n != 2 || first < 0 || last < first ||
			requests.Add(1) > 16384 || requestedBytes.Add(last-first+1) > 512<<20 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		body := served[key]
		if body == nil {
			t.Error("routing requested a tile outside the selected quadrant")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", `"catalog-tag"`)
		http.ServeContent(w, req, key, time.Time{}, bytes.NewReader(body))
	}))
	defer server.Close()
	r, err = NewRouter(t.Context(), catalog, &Options{Endpoint: server.URL, Client: server.Client(), MaxWindows: 1, MaxRequests: 2})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	values, valid := make([]float64, w.Len()), make([]bool, w.Len())
	start = time.Now()
	if err := r.Fill(ctx, w, values, valid); err != nil {
		t.Fatalf("full pole-adjacent native chunk: %v; requests %d, bytes %d", err, requests.Load(), requestedBytes.Load())
	}
	g := w.Grid()
	var populated int
	for i, v := range values {
		if valid[i] {
			populated++
			if !(math.Abs(v-125) <= 1e-9) {
				t.Fatalf("cell %d has %g, want 125", i, v)
			}
		} else {
			// Only the public lattice's missing southmost post can make
			// the immediate vicinity of the pole invalid. Everything more
			// than 100 m away is well inside the served tiles.
			x, y := g.Centre(i/int(w.Cols), i%int(w.Cols))
			if math.Hypot(x-2e6, y-2e6) > 100 {
				t.Fatalf("unexpected invalid cell %d at %g,%g", i, x, y)
			}
		}
	}
	// Compare the exact subsampling of individual cells, including the
	// singular corner and cells far from the pole, with an independent
	// single-cell lease of the actual native sampler.
	for _, rc := range [][2]uint64{{0, 0}, {0, 1}, {10, 10}, {99, 10}, {250, 750}, {999, 999}} {
		cell := space.Window{Zone: w.Zone, Level: w.Level, Row: w.Row + rc[0], Col: w.Col + rc[1], Rows: 1, Cols: 1}
		v, m := make([]float64, 1), make([]bool, 1)
		if err := r.WithWindow(ctx, cell, func(tiles []TileRaster) error {
			inputs := make([]source.MosaicTile, len(tiles))
			for i, tile := range tiles {
				inputs[i] = source.MosaicTile{Key: tile.Key, Raster: tile.Raster}
			}
			s, err := source.NewRasterMosaic(inputs)
			if err != nil {
				return err
			}
			return s.Fill(ctx, cell, v, m)
		}); err != nil {
			t.Fatalf("independent polar cell %v: %v", rc, err)
		}
		i := rc[0]*w.Cols + rc[1]
		if m[0] != valid[i] || m[0] && v[0] != values[i] {
			t.Fatalf("split changed sample at %v: %g/%t, %g/%t", rc, values[i], valid[i], v[0], m[0])
		}
	}
	if populated < w.Len()-20 {
		t.Fatalf("unexpected loss of polar coverage: %d/%d valid", populated, w.Len())
	}
	t.Logf("completed native chunk with %d/%d valid cells, %d GETs requesting %d bytes, %s", populated, w.Len(), requests.Load(), requestedBytes.Load(), time.Since(start).Round(time.Millisecond))
}
