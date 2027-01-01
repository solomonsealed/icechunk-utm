package source

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/solomonsealed/geozarr-go/cogsrc"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
	zarr "github.com/solomonsealed/zarr-go"
)

const bandFixture = "testdata/cogmosaic-bands"

type bandReference struct {
	GDAL    string
	Tiles   []LockedCOG
	Targets []struct {
		Zone                      space.Zone
		Level                     string
		Size                      uint64
		X0, Y1                    float64
		Valid                     int
		Reference, SHA256, Oracle string
	}
}

func loadBandReference(t *testing.T) ([]MosaicTile, bandReference) {
	t.Helper()
	var reference bandReference
	raw, err := os.ReadFile(filepath.Join(bandFixture, "reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &reference); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, a := range reference.Tiles {
		raw, err := os.ReadFile(filepath.Join(bandFixture, a.Key))
		if err != nil || int64(len(raw)) != a.Size || fmt.Sprintf("%x", sha256.Sum256(raw)) != a.SHA256 {
			t.Fatalf("fixture %q identity: %v", a.Key, err)
		}
		keys = append(keys, a.Key)
	}
	return openMosaicFixture(t, bandFixture, keys), reference
}

func openMosaicFixture(t *testing.T, dir string, keys []string) []MosaicTile {
	t.Helper()
	st := zarr.NewLocalStoreReadOnly(dir)
	var tiles []MosaicTile
	frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
	for _, key := range keys {
		ds, err := cogsrc.Open(t.Context(), st, key, nil)
		if err != nil {
			t.Fatal(err)
		}
		r, err := NewRaster(t.Context(), ds, cogsrc.DataName, &RasterOptions{Frame: &frame})
		if err != nil {
			t.Fatal(err)
		}
		tiles = append(tiles, MosaicTile{Key: key, Raster: r})
	}
	return tiles
}

func makeRasterMosaic(t *testing.T, tiles []MosaicTile) *RasterMosaic {
	t.Helper()
	m, err := NewRasterMosaic(tiles)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func mosaicWindow(t *testing.T, zone space.Zone, level space.Level, x0, y1 float64, size uint64) space.Window {
	t.Helper()
	l := space.Layout{Zone: zone, Level: level}
	r, c, ok := l.CellOf(x0+level.Cell()/2, y1-level.Cell()/2)
	if !ok || l.XEdge(c) != x0 || l.YEdge(r) != y1 {
		t.Fatal("off-grid reference window")
	}
	return space.Window{Zone: zone, Level: level, Row: r, Col: c, Rows: size, Cols: size}
}

func checkRasterMosaicReference(t *testing.T, m *RasterMosaic, reference bandReference, dateline bool) {
	t.Helper()
	for _, target := range reference.Targets {
		zone := target.Zone
		if dateline {
			if zone == 34 {
				zone = 60
			} else {
				zone = 1
			}
		}
		level, err := space.ParseLevel(target.Level)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(zone.String()+"/"+target.Level, func(t *testing.T) {
			w := mosaicWindow(t, zone, level, target.X0, target.Y1, target.Size)
			got, valid := make([]float64, w.Len()), make([]bool, w.Len())
			if err := m.Fill(t.Context(), w, got, valid); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(bandFixture, target.Reference))
			if err != nil || len(raw) != 4*w.Len() || fmt.Sprintf("%x", sha256.Sum256(raw)) != target.SHA256 {
				t.Fatalf("wrong reference %q: %v", target.Reference, err)
			}
			var n, maskDiff int
			var maxDiff, squared float64
			for i, v := range got {
				want := float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:])))
				if valid[i] != !math.IsNaN(want) {
					maskDiff++
					continue
				}
				if valid[i] {
					d := v - want
					maxDiff = max(maxDiff, math.Abs(d))
					squared += d * d
					n++
				}
			}
			t.Logf("%s: valid %d/%d, mask differences %d, RMS %.7f m, max %.7f m", target.Oracle, n, w.Len(), maskDiff, math.Sqrt(squared/float64(n)), maxDiff)
			if maskDiff != 0 || n != target.Valid || maxDiff > 0.001 {
				t.Fatalf("band comparison differs")
			}
		})
	}
}

func TestRasterMosaicMixedBandReference(t *testing.T) {
	tiles, reference := loadBandReference(t)
	m := makeRasterMosaic(t, tiles)
	if len(m.bands) != 2 || math.Abs(m.bands[0].dx*3600-3) > 1e-8 || math.Abs(m.bands[1].dx*3600-2) > 1e-8 || m.bands[0].end != m.bands[1].first {
		t.Fatalf("unexpected bands %+v", m.bands)
	}
	checkRasterMosaicReference(t, m, reference, false)
	// Translating the source 156 degrees east puts the same two-dimensional
	// seam at the antimeridian. The UTM 60/01 windows have the same local
	// projected coordinates as the independent 34/35 references.
	for i := range tiles {
		r := *tiles[i].Raster
		x, _ := r.grid.Centre(0, 0)
		r.grid.Transform[2] = space.WrapLon(x+156) - r.grid.Transform[0]/2
		tiles[i].Raster = &r
	}
	slices.Reverse(tiles)
	checkRasterMosaicReference(t, makeRasterMosaic(t, tiles), reference, true)
}

func newSampler(ctx context.Context, m *RasterMosaic) *mosaicSampler {
	return &mosaicSampler{m: m, ctx: ctx, blocks: map[mosaicBlockKey]mosaicReadBlock{}}
}

func getTile(tiles []MosaicTile, key string) *Raster {
	for _, t := range tiles {
		if t.Key == key {
			return t.Raster
		}
	}
	return nil
}

func fixturePost(t *testing.T, tiles []MosaicTile, key string, row, col int) float64 {
	t.Helper()
	r := getTile(tiles, key)
	v, err := r.read(t.Context(), row, col, 1, 1)
	if err != nil || len(v) != 1 {
		t.Fatalf("post %s: %v", key, err)
	}
	return v[0]
}

func TestRasterMosaicPostWeightsAndMissingNeighbors(t *testing.T) {
	tiles, _ := loadBandReference(t)
	// Sample between the two latitudes straddling 70 N and on the
	// longitudinal seam. North neighbors are 3 arcsec apart, south
	// neighbors are 2 arcsec apart. These four raw weights are independent
	// of any intermediate resampling or grid resolution.
	nw := fixturePost(t, tiles, "north-west.tif", 35, 29)
	ne := fixturePost(t, tiles, "north-east.tif", 35, 0)
	sw := fixturePost(t, tiles, "south-west.tif", 0, 44)
	se := fixturePost(t, tiles, "south-east.tif", 0, 0)
	d := 1.0 / 3600
	check := func(tiles []MosaicTile, lon, lat, want float64, valid bool) {
		t.Helper()
		s := newSampler(t.Context(), makeRasterMosaic(t, tiles))
		got, ok, err := s.bilinear(lon, lat)
		if err != nil || ok != valid || (ok && math.Abs(got-want) > 1e-6) {
			t.Fatalf("sample %.9f %.9f: %.9f/%v, want %.9f/%v, %v", lon, lat, got, ok, want, valid, err)
		}
	}
	check(tiles, 24-d, 70+d/2, nw/6+ne/3+sw/4+se/4, true)
	missing := slices.DeleteFunc(slices.Clone(tiles), func(t MosaicTile) bool { return t.Key == "north-east.tif" })
	check(missing, 24-d, 70+d/2, (nw/6+sw/4+se/4)/(2.0/3), true)
	check(missing, 24-d/10, 70+0.8*d, 0, false)
	south := slices.DeleteFunc(slices.Clone(tiles), func(t MosaicTile) bool { return strings.HasPrefix(t.Key, "north-") })
	check(south, 24-d, 70+0.25*d, (sw+se)/2, true)
	check(south, 24-d, 70+0.75*d, 0, false)
	// A distant band cannot change samples or supersampling density in a
	// destination window lying fully within the other band.
	all, one := makeRasterMosaic(t, tiles), makeRasterMosaic(t, south)
	lay := space.Layout{Zone: 34, Level: space.M25}
	x, y, err := space.Zone(34).CRS().Forward(24, 70-12*d)
	if err != nil {
		t.Fatal(err)
	}
	r, c, ok := lay.CellOf(x, y)
	if !ok {
		t.Fatal("bad test position")
	}
	w := space.Window{Zone: 34, Level: space.M25, Row: r, Col: c, Rows: 8, Cols: 8}
	a, b := make([]float64, w.Len()), make([]float64, w.Len())
	am, bm := make([]bool, w.Len()), make([]bool, w.Len())
	if err := all.Fill(t.Context(), w, a, am); err != nil {
		t.Fatal(err)
	}
	if err := one.Fill(t.Context(), w, b, bm); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(am, bm) {
		t.Fatal("irrelevant band changed validity")
	}
	for i := range a {
		if am[i] && math.Abs(a[i]-b[i]) > 1e-6 {
			t.Fatalf("irrelevant band changed sample %d", i)
		}
	}
}

func TestRasterMosaicUnrelatedTileSampling(t *testing.T) {
	tiles, _ := loadBandReference(t)
	north := []MosaicTile{{Key: "north-east", Raster: getTile(tiles, "north-east.tif")}}
	withDistant := append(slices.Clone(north), MosaicTile{Key: "south-west", Raster: getTile(tiles, "south-west.tif")})
	one, both := makeRasterMosaic(t, north), makeRasterMosaic(t, withDistant)
	// The fine southern band is absent at this longitude, even though a
	// finer tile from the same latitude band is available farther west.
	// Adding it must not change the density or values of the northern
	// edge samples, including those whose footprints reach south.
	lay := space.Layout{Zone: 35, Level: space.M25}
	x, y, err := space.Zone(35).CRS().Forward(24+40.0/3600, 70+0.5/3600)
	if err != nil {
		t.Fatal(err)
	}
	r, c, ok := lay.CellOf(x, y)
	if !ok {
		t.Fatal("outside destination grid")
	}
	w := space.Window{Zone: 35, Level: space.M25, Row: r - 3, Col: c - 3, Rows: 6, Cols: 6}
	a, b := make([]float64, w.Len()), make([]float64, w.Len())
	am, bm := make([]bool, w.Len()), make([]bool, w.Len())
	if err := one.Fill(t.Context(), w, a, am); err != nil {
		t.Fatal(err)
	}
	if err := both.Fill(t.Context(), w, b, bm); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(am, bm) || !slices.Contains(am, true) || !slices.Contains(am, false) {
		t.Fatalf("different or trivial masks %v, %v", am, bm)
	}
	for i := range a {
		if am[i] && math.Abs(a[i]-b[i]) > 1e-6 {
			t.Fatalf("distant tile changed sample %d: %v vs %v", i, a[i], b[i])
		}
	}
}

func TestRasterMosaicBlockReuseAndBudget(t *testing.T) {
	tiles, _ := loadBandReference(t)
	m := makeRasterMosaic(t, tiles)
	s := newSampler(t.Context(), m)
	d := 1.0 / 3600
	if _, ok, err := s.bilinear(24-d, 70+d/2); err != nil || !ok {
		t.Fatalf("first seam sample: %v", err)
	}
	if len(s.blocks) != 4 || s.cells == 0 {
		t.Fatalf("source blocks %d, cells %d", len(s.blocks), s.cells)
	}
	cells := s.cells
	if _, ok, err := s.bilinear(24-d/2, 70+d/3); err != nil || !ok || len(s.blocks) != 4 || s.cells != cells {
		t.Fatalf("neighboring sample reread blocks: %v", err)
	}
	s = newSampler(t.Context(), m)
	s.cells = maxBandMosaicReadCells
	if _, _, err := s.bilinear(24-d, 70+d/2); !errors.Is(err, warp.ErrTooLarge) || len(s.blocks) != 0 {
		t.Fatalf("over-budget block read: %v", err)
	}
}

func TestRasterMosaicRefusesAmbiguousBands(t *testing.T) {
	tiles, _ := loadBandReference(t)
	for _, test := range []struct {
		name   string
		change func(*Raster)
	}{
		{"latitude offset", func(r *Raster) { r.grid.Transform[5] += r.grid.Transform[4] / 3 }},
		{"mixed overlap", func(r *Raster) { r.grid.Transform[5] += r.grid.Transform[4] }},
		{"longitude offset", func(r *Raster) { r.grid.Transform[2] += r.grid.Transform[0] / 3 }},
		{"frame", func(r *Raster) { r.frame.Vertical = "NAVD88" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			bad := slices.Clone(tiles)
			r := *bad[0].Raster
			test.change(&r)
			bad[0].Raster = &r
			if _, err := NewRasterMosaic(bad); err == nil {
				t.Fatal("ambiguous band accepted")
			}
		})
	}
	if _, err := NewRasterMosaic(nil); err == nil {
		t.Fatal("empty tile set accepted")
	}
	if _, err := NewRasterMosaic(append(tiles, tiles[0])); err == nil {
		t.Fatal("duplicate tile accepted")
	}
}

func TestRasterMosaicAlignedCompatibilityAndOverlap(t *testing.T) {
	dir := "../consistency/testdata/copernicus-mosaic"
	var lock struct{ Tiles []LockedCOG }
	raw, err := os.ReadFile(filepath.Join(dir, "lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &lock); err != nil {
		t.Fatal(err)
	}
	var capBytes int64
	var keys []string
	for _, a := range lock.Tiles {
		capBytes += a.Size
		keys = append(keys, a.Key)
	}
	old, err := OpenLocalCOGMosaic(t.Context(), dir, lock.Tiles, capBytes)
	if err != nil {
		t.Fatal(err)
	}
	m := makeRasterMosaic(t, openMosaicFixture(t, dir, keys))
	w := mosaicWindow(t, 34, space.M25, 610725, 7825375, 80)
	a, b := make([]float64, w.Len()), make([]float64, w.Len())
	am, bm := make([]bool, w.Len()), make([]bool, w.Len())
	if err := old.Fill(t.Context(), w, a, am); err != nil {
		t.Fatal(err)
	}
	if err := m.Fill(t.Context(), w, b, bm); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(am, bm) {
		t.Fatal("aligned validity changed")
	}
	for i := range a {
		if am[i] && math.Abs(a[i]-b[i]) > 0.01 {
			t.Fatalf("aligned sample %d: %f vs %f", i, a[i], b[i])
		}
	}
	conflict := makeRasterMosaic(t, openMosaicFixture(t, dir, []string{"west.tif", "east-conflict.tif"}))
	if err := conflict.Fill(t.Context(), w, b, bm); err == nil || !strings.Contains(err.Error(), "conflicting overlapping COG posts") {
		t.Fatalf("conflict accepted: %v", err)
	}
}

// Positions that are interpolated within a square of cells agree with the exact
// inverse to 0.6 mm, and do not depend on the window. Next to a pole all are
// exact, and in the middle of a zone nearly none has to be.
func TestMosaicPositions(t *testing.T) {
	m := &RasterMosaic{dy: 1.0 / 3600}
	rng := rand.New(rand.NewPCG(124, 0))
	for _, c := range []struct {
		name     string
		zone     space.Zone
		lon, lat float64
		smooth   float64 // the least share of squares
	}{
		{"middle latitudes", 32, 9.5, 47.3, 1},
		{"equator", 32, 7, 0, 1},
		{"north", 34, 23.9, 70, 1},
		{"edge of a zone", 32, 12.05, 60, 1},
		{"antimeridian", 1, 179.98, 52, 1},
		{"far north", 33, 14, 83.5, 0.9},
		{"polar cap", space.UPSSouth, 30, -85, 0.9},
		{"pole", space.UPSSouth, 0, -89.95, 0},
	} {
		x, y, err := c.zone.CRS().Forward(c.lon, c.lat)
		if err != nil {
			t.Fatal(err)
		}
		row, col, ok := (space.Layout{Zone: c.zone, Level: space.M25}).CellOf(x, y)
		if !ok {
			t.Fatalf("%s: outside the grid", c.name)
		}
		w := space.Window{Zone: c.zone, Level: space.M25, Row: row - 200, Col: col - 200, Rows: 400, Cols: 400}
		part := space.Window{Zone: c.zone, Level: space.M25, Row: w.Row + 37, Col: w.Col + 211, Rows: 90, Cols: 55}
		whole, piece := newMosaicPositions(m, w), newMosaicPositions(m, part)
		smooth, squares, worst := 0, 0, 0.0
		for r := range w.Rows {
			row := w.Row + r
			whole.load(row)
			if r == 0 || row%positionCells == 0 {
				for _, q := range whole.squares {
					squares++
					if q.smooth {
						smooth++
					}
				}
			}
			for range 20 {
				col, fx, fy := w.Col+rng.Uint64N(w.Cols), rng.Float64(), rng.Float64()
				got, want := whole.at(row, col, fx, fy), whole.exact(row, col, fx, fy)
				if !got.ok || !want.ok {
					t.Fatalf("%s: no position at %d, %d", c.name, row, col)
				}
				dlon := math.Abs(space.WrapLon(got.lon-want.lon)) * math.Cos(want.lat*math.Pi/180)
				worst = max(worst, 111_320*dlon, 111_320*math.Abs(got.lat-want.lat))
				if row >= part.Row && row < part.Row+part.Rows && col >= part.Col && col < part.Col+part.Cols {
					piece.load(row)
					if p := piece.at(row, col, fx, fy); p != got {
						t.Fatalf("%s: %v in a part of the window, %v in the whole", c.name, p, got)
					}
				}
			}
		}
		share := float64(smooth) / float64(squares)
		if worst > 0.0006 || share < c.smooth || c.smooth == 0 && smooth != 0 {
			t.Errorf("%s: off by %.2g m, %.2f of the squares interpolated", c.name, worst, share)
		}
	}
}

// A sample from the block of the last one has the same bits as one that finds
// its four posts on its own: inside a tile, across tiles and latitude bands, and
// next to posts without data.
func TestMosaicNearBlock(t *testing.T) {
	tiles, _ := loadBandReference(t)
	m := makeRasterMosaic(t, tiles)
	s := newSampler(t.Context(), m)
	rng := rand.New(rand.NewPCG(124, 1))
	near, valid := 0, 0
	lon, lat := 24.0, 70.0
	for i := range 40_000 {
		if i%50 == 0 {
			lon, lat = 24+(rng.Float64()-0.5)*0.02, 70+(rng.Float64()-0.5)*0.01
		}
		lon, lat = lon+(rng.Float64()-0.5)*1e-3, lat+(rng.Float64()-0.5)*5e-4
		if rng.IntN(10) == 0 { // exactly on a row of posts
			lat = m.north - math.Round((m.north-lat)/m.dy)*m.dy
		}
		if _, ok := s.near.sample(lon, (m.north-lat)/m.dy); ok {
			near++
		}
		plain := *s
		plain.near = mosaicNear{}
		got, ok, err := s.bilinear(lon, lat)
		if err != nil {
			t.Fatal(err)
		}
		want, wantOK, err := plain.bilinear(lon, lat)
		if err != nil {
			t.Fatal(err)
		}
		if ok != wantOK || math.Float64bits(got) != math.Float64bits(want) {
			t.Fatalf("%v, %v: %v, %t from the last block, want %v, %t", lon, lat, got, ok, want, wantOK)
		}
		if ok {
			valid++
		}
	}
	if near < 10_000 || near > 39_000 || valid < 10_000 || valid == 40_000 {
		t.Errorf("%d samples from the last block, %d valid", near, valid)
	}
}
