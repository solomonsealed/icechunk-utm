package source_test

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/source/coghttp"
	"github.com/solomonsealed/icechunk-utm/space"
)

type bandPublicTile struct {
	lat, lon, cols int
	etag           string
	size           int64
}

// Identities from the 2026-12-18 public catalog lock recorded in
// consistency/copernicus-glo30-plan.md. All reads use the actual pinned
// coghttp opener and a finite, opt-in public range budget.
var bandPublicTiles = []bandPublicTile{
	{49, 10, 3600, "4c347b70156a862419779dcb207b2b12", 42445646},
	{50, 10, 2400, "f7ca6e69e7dcbdbef719410ca05fa14b", 29797276},
	{59, 10, 2400, "03bffdb34c18563257d7d5c95345c4c9", 25612714},
	{60, 10, 1800, "837f97962a6f517a8f399ecb8b526990", 21547276},
	{69, 23, 1800, "f0719da9fd4ab6acfdfced8297536744", 21153571},
	{70, 23, 1200, "32c7951a03959fd25f80fb37096d3a55", 9174937},
	{79, 20, 1200, "1f01db6dab34265a4938458f4d736a45", 7054757},
	{80, 20, 720, "beb15b9da5a1f4a36c2eab4c6d5ef1e6", 3177058},
	{-85, 20, 720, "939d5515653cedfedd9f80ae29e76f8d", 6698327},
	{-86, 20, 360, "9416ac91269bdfc03a9b47fbf08e93a9", 3451601},
}

func (t bandPublicTile) key() string {
	ns, lat := "N", t.lat
	if lat < 0 {
		ns, lat = "S", -lat
	}
	stem := fmt.Sprintf("Copernicus_DSM_COG_10_%s%02d_00_E%03d_00_DEM", ns, lat, t.lon)
	return stem + "/" + stem + ".tif"
}

type publicBandBudget struct {
	mu           sync.Mutex
	calls, bytes int64
	byPath       map[string]int
	maxBytes     int64
}

func (b *publicBandBudget) RoundTrip(req *http.Request) (*http.Response, error) {
	s, ok := strings.CutPrefix(req.Header.Get("Range"), "bytes=")
	a, z, found := strings.Cut(s, "-")
	first, e1 := strconv.ParseInt(a, 10, 64)
	last, e2 := strconv.ParseInt(z, 10, 64)
	if req.Method != http.MethodGet || !ok || !found || e1 != nil || e2 != nil || first < 0 || last < first || last-first >= b.maxBytes {
		return nil, fmt.Errorf("public band proof needs a bounded range GET")
	}
	b.mu.Lock()
	if b.calls >= 40 || last-first+1 > b.maxBytes-b.bytes {
		b.mu.Unlock()
		return nil, fmt.Errorf("public band proof range budget exhausted")
	}
	b.calls++
	b.bytes += last - first + 1
	b.byPath[req.URL.Path]++
	b.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

func TestRasterMosaicPublicBand(t *testing.T) {
	if os.Getenv("UTM_LIVE") == "" {
		t.Skip("set UTM_LIVE=1 to inspect pinned public GLO-30 band transitions")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	budget := &publicBandBudget{maxBytes: 8 << 20, byPath: map[string]int{}}
	client := &http.Client{Timeout: 30 * time.Second, Transport: budget}
	frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
	var seam []source.MosaicTile
	for _, tile := range bandPublicTiles {
		key := tile.key()
		obj := coghttp.Object{URL: "https://copernicus-dem-30m.s3.amazonaws.com/" + key, ETag: tile.etag, Size: tile.size}
		r, err := coghttp.Open(ctx, obj, client, &source.RasterOptions{Frame: &frame})
		if err != nil {
			t.Fatal(err)
		}
		g := r.Grid()
		x0, y0 := g.Centre(0, 0)
		x1, y1 := g.Centre(g.Rows-1, g.Cols-1)
		dx, dy := 1/float64(tile.cols), 1.0/3600
		if g.Rows != 3600 || g.Cols != tile.cols || math.Abs(g.Transform[0]-dx) > 1e-12 || math.Abs(g.Transform[4]+dy) > 1e-12 ||
			math.Abs(x0-float64(tile.lon)) > 1e-8 || math.Abs(y0-float64(tile.lat+1)) > 1e-8 ||
			math.Abs(x1-(float64(tile.lon+1)-dx)) > 1e-8 || math.Abs(y1-(float64(tile.lat)+dy)) > 1e-8 {
			t.Fatalf("unexpected public tile registration %s: %+v", key, g)
		}
		t.Logf("latitude %+d longitude %+d: %d x %d, %.1f\" by 1\", last centres %.9f %.9f", tile.lat, tile.lon, g.Cols, g.Rows, dx*3600, x1, y1)
		if tile.lat == 69 || tile.lat == 70 {
			seam = append(seam, source.MosaicTile{Key: key, Raster: r})
		}
	}
	t.Logf("metadata: %d ranges, %d requested bytes", budget.calls, budget.bytes)
	before := map[string]int{}
	for _, tile := range seam {
		before[tile.Key] = budget.byPath["/"+tile.Key]
	}
	m, err := source.NewRasterMosaic(seam)
	if err != nil {
		t.Fatal(err)
	}
	zone := space.Zone(34)
	x, y, err := zone.CRS().Forward(23.5, 70)
	if err != nil {
		t.Fatal(err)
	}
	layout := space.Layout{Zone: zone, Level: space.M25}
	row, col, ok := layout.CellOf(x, y)
	if !ok {
		t.Fatal("invalid seam window")
	}
	w := space.Window{Zone: zone, Level: space.M25, Row: row - 8, Col: col - 8, Rows: 16, Cols: 16}
	values, valid := make([]float64, w.Len()), make([]bool, w.Len())
	if err := m.Fill(ctx, w, values, valid); err != nil {
		t.Fatal(err)
	}
	var n int
	lo, hi := math.Inf(1), math.Inf(-1)
	for i, v := range values {
		if valid[i] {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Fatal("nonfinite valid height")
			}
			n++
			lo, hi = min(lo, v), max(hi, v)
		}
	}
	if n != w.Len() {
		t.Fatalf("valid %d/%d actual seam cells", n, w.Len())
	}
	for _, tile := range seam {
		if budget.byPath["/"+tile.Key] <= before[tile.Key] {
			t.Fatalf("seam did not read source posts from %s", tile.Key)
		}
	}
	t.Logf("actual 70 N seam: %d valid cells, %.3f to %.3f m; total %d ranges, %d requested bytes", n, lo, hi, budget.calls, budget.bytes)
}
