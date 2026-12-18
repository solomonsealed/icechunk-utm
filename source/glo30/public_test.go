package glo30

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solomonsealed/icechunk-utm/space"
)

// The full recorded inventory lives outside Git. Test its exact identity,
// complete routing index and representative public tile headers on request.
// The default suite requires only the generated local fixtures.
func TestRecordedCatalog(t *testing.T) {
	path := os.Getenv("UTM_GLO30_CATALOG")
	if path == "" {
		t.Skip("set UTM_GLO30_CATALOG to the recorded GLO-30 catalog JSONL")
	}
	const sha = "60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942"
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := ReadCatalog(f, sha)
	if err != nil {
		t.Fatal(err)
	}
	if c.Len() != 26450 || c.SourceBytes() != 589148446615 {
		t.Fatalf("recorded inventory changed: %d tiles, %d bytes", c.Len(), c.SourceBytes())
	}
	var requests, bytesRequested atomic.Int64
	defer func() {
		t.Logf("aggregate requested ranges: %d GETs, %d bytes", requests.Load(), bytesRequested.Load())
	}()
	// Check the total range budget before issuing each read, including tile
	// metadata. No request is made when UTM_LIVE is unset.
	client := &http.Client{Timeout: 30 * time.Second, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if os.Getenv("UTM_LIVE") == "" {
			return nil, fmt.Errorf("recorded catalog index should not read objects")
		}
		span, ok := strings.CutPrefix(req.Header.Get("Range"), "bytes=")
		a, b, split := strings.Cut(span, "-")
		first, err1 := strconv.ParseInt(a, 10, 64)
		last, err2 := strconv.ParseInt(b, 10, 64)
		if !ok || !split || err1 != nil || err2 != nil || first < 0 || last < first || last-first >= 4<<20 ||
			requests.Add(1) > 64 || bytesRequested.Add(last-first+1) > 4<<20 {
			return nil, fmt.Errorf("public fixture read budget exceeded")
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	start := time.Now()
	r, err := NewRouter(t.Context(), c, &Options{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 0 {
		t.Fatal("index construction fetched a COG")
	}
	boxes, err := r.CoverageAt(t.Context(), space.M25)
	if err != nil || len(boxes) != c.Len() {
		t.Fatalf("sparse coverage: %v, %d", err, len(boxes))
	}
	var binEntries int
	for _, entries := range r.geometry.bins {
		binEntries += len(entries)
	}
	t.Logf("indexed %d tiles and %d bin entries in %d bins, %s, zero HTTP requests", c.Len(), binEntries, len(r.geometry.bins), time.Since(start).Round(time.Millisecond))

	// Route metadata at the center of one actual tile in each latitude band,
	// including the Antarctic tile row at the pole. Open these only when live
	// reading is enabled, under the aggregate client budget above.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	for _, lat := range []int{0, 50, 60, 70, 80, -90} {
		var tile Tile
		for _, t := range c.tiles {
			if t.Lat == lat {
				tile = t
				break
			}
		}
		if tile.Key == "" {
			t.Fatalf("no recorded tile at latitude %d", lat)
		}
		lon, lat := float64(tile.Lon)+0.5, float64(tile.Lat)+0.5
		w := windowAt(t, space.ZoneOf(lon, lat), lon, lat, 1)
		candidates, err := r.Tiles(w)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, v := range candidates {
			if v == tile {
				found = true
			}
		}
		if !found {
			t.Fatalf("index missed recorded tile %q", tile.Key)
		}
		if os.Getenv("UTM_LIVE") != "" {
			if err := r.WithWindow(ctx, w, func(ts []TileRaster) error {
				for _, v := range ts {
					if v.Tile == tile {
						t.Logf("validated actual catalog tile %s, %d rows x %d columns, %d selected tiles", tile.Key, v.Raster.Grid().Rows, v.Raster.Grid().Cols, len(ts))
						return nil
					}
				}
				return fmt.Errorf("opened tiles omit %s", tile.Key)
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if os.Getenv("UTM_LIVE") == "" {
		return
	}

	// Use the existing independent gdalwarp reference for the N70 E023 tile.
	// This window is interior to one tile, so the real pinned Raster suffices
	// for this check. Cross-tile sampling will use the mosaic sampler.
	layout := space.Layout{Zone: 35, Level: space.M25}
	row, col, ok := layout.CellOf(385150+12.5, 7825725-12.5)
	if !ok {
		t.Fatal("recorded destination is outside the grid")
	}
	w := space.Window{Zone: 35, Level: space.M25, Row: row, Col: col, Rows: 16, Cols: 16}
	if err := r.WithWindow(ctx, w, func(ts []TileRaster) error {
		for _, tile := range ts {
			if tile.Lat != 70 || tile.Lon != 23 {
				continue
			}
			got, valid := make([]float64, w.Len()), make([]bool, w.Len())
			if err := tile.Raster.Fill(ctx, w, got, valid); err != nil {
				return err
			}
			want, err := os.ReadFile("../../consistency/testdata/copernicus_N70_E023_35.bin")
			if err != nil {
				return err
			}
			maxDiff := 0.0
			for i, value := range got {
				j := (i/16*100 + i%16) * 4
				x := float64(math.Float32frombits(binary.LittleEndian.Uint32(want[j:])))
				if !valid[i] || math.IsNaN(x) {
					return fmt.Errorf("unexpected cell validity at %d", i)
				}
				maxDiff = max(maxDiff, math.Abs(value-x))
			}
			if !(maxDiff <= 0.05) {
				return fmt.Errorf("GDAL maximum difference %g m", maxDiff)
			}
			t.Logf("256 actual N70 E023 cells agree with GDAL within %.6f m; all live checks: %d GETs, %d requested bytes", maxDiff, requests.Load(), bytesRequested.Load())
			return nil
		}
		return fmt.Errorf("router omitted the GDAL reference tile")
	}); err != nil {
		t.Fatal(err)
	}
}
