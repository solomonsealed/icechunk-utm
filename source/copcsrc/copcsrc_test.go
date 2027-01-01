package copcsrc_test

import (
	"context"
	"math"
	"math/rand/v2"
	"testing"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/build"
	"github.com/solomonsealed/copc-go/grid"
	"github.com/solomonsealed/copc-go/las"
	geozarr "github.com/solomonsealed/geozarr-go"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source/copcsrc"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

// utm33 is WGS 84 / UTM zone 33N, as PROJ writes it in WKT1.
const utm33 = `PROJCS["WGS 84 / UTM zone 33N",GEOGCS["WGS 84",DATUM["WGS_1984",SPHEROID["WGS 84",6378137,298.257223563,AUTHORITY["EPSG","7030"]],AUTHORITY["EPSG","6326"]],PRIMEM["Greenwich",0,AUTHORITY["EPSG","8901"]],UNIT["degree",0.0174532925199433,AUTHORITY["EPSG","9122"]],AUTHORITY["EPSG","4326"]],PROJECTION["Transverse_Mercator"],PARAMETER["latitude_of_origin",0],PARAMETER["central_meridian",15],PARAMETER["scale_factor",0.9996],PARAMETER["false_easting",500000],PARAMETER["false_northing",0],UNIT["metre",1,AUTHORITY["EPSG","9001"]],AXIS["Easting",EAST],AXIS["Northing",NORTH],AUTHORITY["EPSG","32633"]]`

// cloud returns a COPC file of points in WGS 84 / UTM zone 33N, 300 m by
// 200 m across 12°E, the 32|33 strip edge: ground (class 2) on a slope, with
// vegetation above it.
func cloud(t *testing.T) *copc.File {
	t.Helper()
	f, err := copc.Open(t.Context(), cloudStore(t), "out.copc.laz", nil)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func cloudStore(t *testing.T) *zarr.MemoryStore {
	t.Helper()
	ctx := context.Background()
	const n = 60_000
	rng := rand.New(rand.NewPCG(1, 2))
	p := las.NewPoints(6, 0, las.XYZ|las.Classification|las.Returns, n)
	for i := range n {
		x, y := 271_550+300*rng.Float64(), 5_204_000+200*rng.Float64()
		z := 400 + 0.05*(x-271_550) + 0.02*(y-5_204_000)
		p.Classification[i] = 2
		if i%3 == 0 {
			z += 2 + 10*rng.Float64()
			p.Classification[i] = 5
		}
		p.X[i], p.Y[i], p.Z[i] = int32(math.Round(x*100)), int32(math.Round(y*100)), int32(math.Round(z*100))
		p.ReturnNumber[i], p.NumberOfReturns[i] = 1, 1
	}
	h := &las.Header{
		VersionMajor: 1, VersionMinor: 4, Format: 6, RecordLength: uint16(las.MinRecordLength(6)),
		Scale: [3]float64{0.01, 0.01, 0.01}, GlobalEncoding: las.EncodingWKT,
	}
	in := &las.MemoryOutput{}
	w, err := las.NewWriter(in, h, []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte(utm33)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WritePoints(p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	store := zarr.NewMemoryStore()
	if err := store.Set(ctx, "in.las", in.Data); err != nil {
		t.Fatal(err)
	}
	out := &las.MemoryOutput{}
	if err := build.Run(ctx, build.Options{Inputs: []copc.Input{{Store: store, Key: "in.las"}}, LeafPoints: 4096}, out); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, "out.copc.laz", out.Data); err != nil {
		t.Fatal(err)
	}
	return store
}

func ground(p *las.Points, i int) bool { return p.Classification[i] == 2 }

// A point cloud across a strip edge lands in both zones, a DEM of its ground
// and a count of all its points, as copc-go's grid gives them from the
// points placed in each zone.
func TestUpdate(t *testing.T) {
	ctx := context.Background()
	f := cloud(t)
	dem, err := copcsrc.New(f, &copcsrc.Options{Keep: ground, Fields: las.Classification})
	if err != nil {
		t.Fatal(err)
	}
	count, err := copcsrc.New(f, &copcsrc.Options{Stat: grid.Count})
	if err != nil {
		t.Fatal(err)
	}
	if fr := dem.Frame(); fr.Horizontal != space.WGS84 {
		t.Fatalf("frame %+v", fr)
	}
	db, err := utmdb.Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	layer := utmdb.Layer{
		Name: "dem", DataType: "float32", Units: "m", Native: space.M1, Zones: []space.Zone{32, 33}, SpatialChunk: 250,
		Extra: []utmdb.Variable{{Name: "count", DataType: "uint16", Fill: uint16(0), Aggregate: utmdb.Sum}},
	}
	if err := db.CreateLayer(ctx, layer); err != nil {
		t.Fatal(err)
	}
	res, err := db.Update(ctx, &utmdb.UpdateOptions{Concurrency: 4},
		utmdb.Patch{Layer: "dem", Source: dem}, utmdb.Patch{Layer: "dem", Variable: "count", Source: count})
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks[32] == 0 || res.Chunks[33] == 0 {
		t.Fatalf("chunks %v", res.Chunks)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch(db.Branch))
	if err != nil {
		t.Fatal(err)
	}
	all, err := f.Query(ctx, copc.Query{Fields: las.XYZ | las.Classification})
	if err != nil {
		t.Fatal(err)
	}
	box, err := dem.BoundsAt(ctx, space.M1)
	if err != nil {
		t.Fatal(err)
	}
	utm, err := geozarr.CRSFromCode("EPSG:32633")
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range []space.Zone{32, 33} {
		// The whole cloud's window in the zone, gridded from the points
		// placed in it.
		var win space.Window
		for _, w := range space.Cover(box, space.M1) {
			if w.Zone == z {
				win = w
			}
		}
		g := win.Grid()
		xs, ys := make([]float64, all.Len()), make([]float64, all.Len())
		for i := range all.Len() {
			lon, lat, _ := utm.Inverse(all.RealX(i), all.RealY(i))
			xs[i], ys[i], _ = g.CRS.Forward(lon, lat)
		}
		frame := grid.Frame{OriginX: g.Transform[2], OriginY: g.Transform[5] - float64(g.Rows), Resolution: 1, Width: g.Cols, Height: g.Rows}
		want, err := grid.Build(ctx, all, grid.Spec{
			Resolution: 1, Stats: []grid.Stat{grid.Min}, Frame: &frame, Keep: ground,
			Position: func(_ *las.Points, i int) (float64, float64) { return xs[i], ys[i] },
		})
		if err != nil {
			t.Fatal(err)
		}
		wantCount, err := grid.Build(ctx, all, grid.Spec{
			Resolution: 1, Stats: []grid.Stat{grid.Count}, Frame: &frame,
			Position: func(_ *las.Points, i int) (float64, float64) { return xs[i], ys[i] },
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.ReadWindow(ctx, "dem", win, nil)
		if err != nil {
			t.Fatal(err)
		}
		gotCount, err := r.ReadWindow(ctx, "dem", win, &utmdb.ReadOptions{Variable: "count"})
		if err != nil {
			t.Fatal(err)
		}
		cells, worst := 0, 0.0
		counts := gotCount.Float64s()
		for i, v := range got.Float64s() {
			w := want.Min[i]
			if math.IsNaN(v) != math.IsNaN(w) {
				t.Fatalf("zone %s, cell %d: %v, want %v", z, i, v, w)
			}
			if !math.IsNaN(w) {
				worst = max(worst, math.Abs(v-w))
				cells++
			}
			// A count of 0 is the fill value: no data.
			if c, n := counts[i], wantCount.Count[i]; c != float64(n) && !(n == 0 && math.IsNaN(c)) {
				t.Fatalf("zone %s, cell %d: count %v, want %d", z, i, c, n)
			}
		}
		if cells < 50_000 || worst > 1e-4 {
			t.Errorf("zone %s: %d cells, within %g m", z, cells, worst)
		}
	}
}
