package consistency

import (
	"context"
	"math"
	"os"
	"sort"
	"testing"

	"github.com/solomonsealed/geozarr-go/icechunksrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-go/storage/httpstore"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// A box of CTrees' global biomass across a strip edge, read straight from its
// public repository, as a (time, y, x) layer. Each zone samples the source on
// its own, so the overlap shows how far two independent resamplings differ, as
// utm's check does. Needs the network: set UTM_LIVE=1.
func TestCTreesAcrossAStripEdge(t *testing.T) {
	if os.Getenv("UTM_LIVE") == "" {
		t.Skip("set UTM_LIVE=1 to read CTrees' repository on S3")
	}
	st := httpstore.NewS3(storage.S3Config{Bucket: "ctrees-agb-100m-global", Prefix: "agb_100m_global", Region: "us-west-2", Anonymous: true},
		&httpstore.Options{NotFoundStatus: []int{403}})
	repo, err := icechunk.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := icechunk.ParseSnapshotID("Q0GD2YB5Y727KYMGCW70") // ard-overviews
	if err != nil {
		t.Fatal(err)
	}
	s, err := repo.ReadonlySession(ctx, icechunk.AtSnapshot(id))
	if err != nil {
		t.Fatal(err)
	}
	ds, err := icechunksrc.Open(ctx, s, "aboveground_biomass")
	if err != nil {
		t.Fatal(err)
	}

	db, err := utmdb.Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{
		Name: "agb", DataType: "int16", Fill: int16(-9999), ScaleFactor: 0.1, Units: "Mg ha-1", Native: space.M100,
		Dims:       []utmdb.Dim{{Name: "time", Size: 26}},
		Provenance: map[string]any{"dataset": "CTrees aboveground biomass 100 m", "licence": "CC-BY-4.0"},
	}); err != nil {
		t.Fatal(err)
	}

	// The Amazon, across the 20|21 edge at 60°W: time steps 2000 and 2025.
	const west, south, east, north = -60.04, -4.30, -59.96, -4.22
	var patches []utmdb.Patch
	for _, tm := range []uint64{0, 25} {
		src, err := source.NewRaster(ctx, ds, "agb", &source.RasterOptions{At: map[string]uint64{"time": tm}})
		if err != nil {
			t.Fatal(err)
		}
		grid := src.Grid()
		t.Logf("source grid: %d × %d, transform %v", grid.Rows, grid.Cols, grid.Transform)
		patches = append(patches, utmdb.Patch{Layer: "agb", At: []uint64{tm}, Source: clipped{src, space.Box{West: west, South: south, East: east, North: north}}})
	}
	res, err := db.Update(ctx, &utmdb.UpdateOptions{Message: "CTrees across 20|21", Concurrency: 4}, patches...)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("chunks written: %v", res.Chunks)
	if res.Chunks[20] == 0 || res.Chunks[21] == 0 {
		t.Fatalf("chunks %v", res.Chunks)
	}
	if _, err := db.RebuildOverviews(ctx, "agb", nil); err != nil {
		t.Fatal(err)
	}

	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	// The same ground points through each zone's stored cells: the overlap's agreement.
	sample := func(z space.Zone, tm uint64, lon, lat float64) float64 {
		x, y, err := z.CRS().Forward(lon, lat)
		if err != nil {
			t.Fatal(err)
		}
		row, col, ok := space.Layout{Zone: z, Level: space.M100}.CellOf(x, y)
		if !ok {
			return math.NaN()
		}
		p, err := r.ReadWindow(ctx, "agb", space.Window{Zone: z, Level: space.M100, Row: row, Col: col, Rows: 1, Cols: 1}, &utmdb.ReadOptions{At: []uint64{tm}})
		if err != nil {
			t.Fatal(err)
		}
		return p.Float64s()[0]
	}
	var diffs []float64
	values := 0
	for i := range 41 {
		for j := range 41 {
			lon, lat := -60.03+0.06*float64(i)/40, -4.29+0.06*float64(j)/40
			a, b := sample(20, 25, lon, lat), sample(21, 25, lon, lat)
			if math.IsNaN(a) || math.IsNaN(b) {
				continue
			}
			values++
			diffs = append(diffs, math.Abs(a-b))
		}
	}
	if values < 1000 {
		t.Fatalf("only %d points hold data in both zones", values)
	}
	sort.Float64s(diffs)
	t.Logf("overlap 20|21 in 2025, Mg/ha: %d points, median |diff| %.2f, p95 %.2f, max %.2f", values, diffs[len(diffs)/2], diffs[len(diffs)*95/100], diffs[len(diffs)-1])

	// Against the source read directly at the nearest cell: bilinear can't stray far.
	grid := patches[1].Source.(clipped).Raster.Grid()
	direct := func(lon, lat float64) float64 {
		rr, cc, err := grid.Transform.RowCol(lon, lat)
		if err != nil {
			t.Fatal(err)
		}
		d, err := ds.Variable("agb").ReadRegion(ctx, []uint64{25, uint64(rr), uint64(cc)}, []uint64{1, 1, 1})
		if err != nil {
			t.Fatal(err)
		}
		v, err := d.Values.Float64s()
		if err != nil {
			t.Fatal(err)
		}
		return v[0]
	}
	var srcDiffs []float64
	for i := range 11 {
		lon, lat := -60.0+0.03, -4.29+0.06*float64(i)/10
		if a, b := sample(21, 25, lon, lat), direct(lon, lat); !math.IsNaN(a) && !math.IsNaN(b) {
			srcDiffs = append(srcDiffs, math.Abs(a-b))
		}
	}
	sort.Float64s(srcDiffs)
	if len(srcDiffs) == 0 {
		t.Fatal("no points against the source")
	}
	t.Logf("against the nearest source cell, Mg/ha: %d points, median |diff| %.2f, max %.2f", len(srcDiffs), srcDiffs[len(srcDiffs)/2], srcDiffs[len(srcDiffs)-1])

	// Time steps stay apart, and the overview holds the same quantity.
	p2000, err := r.Read(ctx, "agb", space.Box{West: -59.99, South: -4.28, East: -59.97, North: -4.26}, 0, &utmdb.ReadOptions{At: []uint64{0}})
	if err != nil {
		t.Fatal(err)
	}
	over, err := r.Read(ctx, "agb", space.Box{West: -59.99, South: -4.28, East: -59.97, North: -4.26}, space.M500, &utmdb.ReadOptions{At: []uint64{0}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("2000 at 100 m: mean %.1f; at 500 m: mean %.1f Mg/ha", mean(p2000[0].Float64s()), mean(over[0].Float64s()))
	if m := mean(p2000[0].Float64s()); m <= 0 || m > 600 {
		t.Errorf("biomass mean %g Mg/ha: decoding is wrong", m)
	}
	if a, b := mean(p2000[0].Float64s()), mean(over[0].Float64s()); math.Abs(a-b) > 0.2*a {
		t.Errorf("means %g and %g", a, b)
	}
}

func mean(v []float64) float64 {
	sum, n := 0.0, 0
	for _, x := range v {
		if !math.IsNaN(x) {
			sum += x
			n++
		}
	}
	return sum / float64(n)
}

// clipped limits a source to a box.
type clipped struct {
	*source.Raster
	box space.Box
}

func (c clipped) Bounds(context.Context) (space.Box, error) { return c.box, nil }
