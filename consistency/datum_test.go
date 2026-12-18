package consistency

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	geozarr "github.com/solomonsealed/geozarr-go"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

// datumFixture is PROJ's datum shift from NAD83(2011) and NAVD88 heights,
// recorded by record.py datum through synthetic geoid grids.
type datumFixture struct {
	PROJ, Operations string
	Points           []struct {
		Lon, Lat, H, GridLon, GridLat, EGM2008, Ellipsoidal float64
		SourceLon, SourceLat                                float64 // from GridLon and GridLat, without heights
	}
	Raster struct {
		WKT          string
		X0, Y1, Cell float64
		Cols, Rows   int
	}
	Cells []struct {
		Zone                   string
		X, Y, SourceX, SourceY float64
		NAVD88, EGM2008        float64
	}
}

func readDatumFixture(t *testing.T) *datumFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/datum.json")
	if err != nil {
		t.Fatal(err)
	}
	var f datumFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return &f
}

const (
	nad83   = "NAD83 (National Spatial Reference System 2011)"
	navd88  = "North American Vertical Datum 1988"
	egm2008 = "EGM2008"
)

// geoids returns the synthetic GEOID18 on NAD83(2011), the synthetic EGM2008
// on the grid's frame, and ellipsoidal heights in the grid's frame.
func geoids(t *testing.T) []source.Geoid {
	t.Helper()
	return geoidsFrom(t, "testdata/grids")
}

func geoidsFrom(t *testing.T, dir string) []source.Geoid {
	t.Helper()
	grid := func(name string) *geozarr.VerticalShift {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		g, err := geozarr.ReadGTX(f)
		if err != nil {
			t.Fatal(err)
		}
		return &geozarr.VerticalShift{Grids: []*geozarr.VerticalGrid{g}, Multiplier: 1}
	}
	geo, err := geozarr.ParseProjString("+proj=longlat +ellps=GRS80")
	if err != nil {
		t.Fatal(err)
	}
	geo.Datum = nad83
	return []source.Geoid{
		{Vertical: navd88, CRS: geo, N: grid("g2018u0.gtx")},
		{Vertical: egm2008, N: grid("egm08_25.gtx")},
		{Vertical: "ellipsoidal"},
	}
}

// metres returns the distance between two nearby points, in metres.
func metres(lon1, lat1, lon2, lat2 float64) float64 {
	const m = 6378137 * math.Pi / 180
	return math.Hypot((lon1-lon2)*m*math.Cos(lat1*math.Pi/180), (lat1-lat2)*m)
}

// Positions and heights shift from NAD83(2011) and NAVD88 as PROJ shifts
// them, through the transformations it picks, to EGM2008 and to ellipsoidal
// heights at epoch 2020.0.
func TestShiftMatchesPROJ(t *testing.T) {
	f := readDatumFixture(t)
	nad, err := geozarr.ParseWKT(f.Raster.WKT)
	if err != nil {
		t.Fatal(err)
	}
	frame := space.Frame{Horizontal: "NAD83(2011) / UTM zone 11N", Datum: nad.Datum, Vertical: nad.VerticalDatum}
	if frame.Datum != nad83 || frame.Vertical != navd88 {
		t.Fatalf("the WKT reads as %+v", frame)
	}
	var position, height float64
	for _, vertical := range []string{egm2008, "ellipsoidal"} {
		s, err := source.NewShift(nad, frame, vertical, geoids(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range f.Points {
			lon, lat, h, err := s.Forward(p.Lon, p.Lat, p.H)
			if err != nil {
				t.Fatal(err)
			}
			want := p.EGM2008
			if vertical != egm2008 {
				want = p.Ellipsoidal
			}
			// A raster's cells: positions without heights, and heights from there.
			slon, slat, err := s.Inverse(p.GridLon, p.GridLat)
			if err != nil {
				t.Fatal(err)
			}
			gh, err := s.Height(p.GridLon, p.GridLat, p.H)
			if err != nil {
				t.Fatal(err)
			}
			position = max(position, metres(lon, lat, p.GridLon, p.GridLat), metres(slon, slat, p.SourceLon, p.SourceLat))
			height = max(height, math.Abs(h-want), math.Abs(gh-want))
		}
	}
	if position > 1e-6 || height > 1e-6 {
		t.Errorf("from PROJ: positions %.2g m, heights %.2g m", position, height)
	}
	t.Logf("%d points, from PROJ %s: positions within %.2g m, heights within %.2g m", len(f.Points), f.PROJ, position, height)
}

// A NAD83(2011) raster of NAVD88 heights across the 10|11 strip edge lands in
// both zones where PROJ puts it, with PROJ's EGM2008 heights.
func TestShiftedUpdateMatchesPROJ(t *testing.T) {
	ctx := t.Context()
	f := readDatumFixture(t)
	r := f.Raster
	xs, ys := make([]float64, r.Cols), make([]float64, r.Rows)
	vals := make([]float32, r.Rows*r.Cols)
	for col := range xs {
		xs[col] = r.X0 + (float64(col)+0.5)*r.Cell
	}
	for row, y := range ys {
		y = r.Y1 - (float64(row)+0.5)*r.Cell
		ys[row] = y
		for col, x := range xs {
			vals[row*r.Cols+col] = float32(1500 + 0.02*(x-237_000) - 0.01*(y-4_324_000)) // record.py's plane
		}
	}
	xa, _ := zarr.FromSlice([]uint64{uint64(r.Cols)}, xs)
	ya, _ := zarr.FromSlice([]uint64{uint64(r.Rows)}, ys)
	va, _ := zarr.FromSlice([]uint64{uint64(r.Rows), uint64(r.Cols)}, vals)
	spec := &geozarr.DatasetSpec{Variables: []*geozarr.VariableSpec{
		{Name: "x", Dims: []string{"x"}, Data: &geozarr.Data{Values: xa}},
		{Name: "y", Dims: []string{"y"}, Data: &geozarr.Data{Values: ya}},
		{Name: "dem", Dims: []string{"y", "x"}, Data: &geozarr.Data{Values: va}},
	}}
	store := zarr.NewMemoryStore()
	if err := geozarr.Write(ctx, store, "", spec, nil); err != nil {
		t.Fatal(err)
	}
	ds, err := geozarr.Open(ctx, geozarr.StoreSource(store), "")
	if err != nil {
		t.Fatal(err)
	}
	crs, err := geozarr.ParseWKT(r.WKT)
	if err != nil {
		t.Fatal(err)
	}
	raster, err := source.NewRaster(ctx, ds, "dem", &source.RasterOptions{
		CRS: crs, Frame: &space.Frame{Vertical: crs.VerticalDatum}, Geoids: geoids(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := utmdb.Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	layer := utmdb.Layer{
		Name: "dem", DataType: "float32", Units: "m", Native: space.M25, VerticalDatum: egm2008,
		Zones: []space.Zone{10, 11}, SpatialChunk: 250,
	}
	if err := db.CreateLayer(ctx, layer); err != nil {
		t.Fatal(err)
	}
	res, err := db.Update(ctx, &utmdb.UpdateOptions{Concurrency: 4}, utmdb.Patch{Layer: layer.Name, Source: raster})
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks[10] == 0 || res.Chunks[11] == 0 {
		t.Fatalf("chunks %v", res.Chunks)
	}
	reader, err := db.Reader(ctx, icechunk.AtBranch(db.Branch))
	if err != nil {
		t.Fatal(err)
	}
	worst := 0.0
	for _, c := range f.Cells {
		z, err := space.ParseZone(c.Zone)
		if err != nil {
			t.Fatal(err)
		}
		row, col, ok := space.Layout{Zone: z, Level: space.M25}.CellOf(c.X, c.Y)
		if !ok {
			t.Fatalf("%+v is outside the zone", c)
		}
		p, err := reader.ReadWindow(ctx, layer.Name, space.Window{Zone: z, Level: space.M25, Row: row, Col: col, Rows: 1, Cols: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := p.Float64s()[0]
		// float32's step at 1,600 m is 0.12 mm.
		if d := math.Abs(got - c.EGM2008); !(d < 1e-3) {
			t.Errorf("zone %s, (%.1f, %.1f): %.4f m, PROJ %.4f m", c.Zone, c.X, c.Y, got, c.EGM2008)
		} else {
			worst = max(worst, d)
		}
	}
	t.Logf("%d cells in zones 10 and 11, within %.2g m of PROJ's heights", len(f.Cells), worst)
}
