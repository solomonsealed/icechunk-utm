package consistency

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	"github.com/solomonsealed/geozarr-go/cogsrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

type warpFixtureCOG struct {
	cols int
	data []byte
}

func (warpFixtureCOG) Levels() []cog.Size { return nil }

func (f warpFixtureCOG) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	data := make([]byte, w.Width*w.Height*4)
	for row := range w.Height {
		from := ((w.Row+row)*f.cols + w.Col) * 4
		to := row * w.Width * 4
		copy(data[to:to+w.Width*4], f.data[from:from+w.Width*4])
	}
	return &zarr.NDArray{
		Shape: []uint64{1, uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("float32"), Data: data,
	}, nil
}

// Write the source of the recorded GDAL warp as a COG, then compare the
// values that Update actually commits on both sides of the strip edge.
func TestCOGInputAgainstRecordedGdalwarp(t *testing.T) {
	ctx := t.Context()
	var fixture struct {
		Rows, Cols int
		Transform  [6]float64
		Targets    []gdalWarp
	}
	raw, err := os.ReadFile("testdata/warp.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	values, err := os.ReadFile("testdata/warp_source.bin")
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != fixture.Rows*fixture.Cols*4 {
		t.Fatal("warp source size differs from its metadata")
	}

	const key = "dem.tif"
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, key))
	if err != nil {
		t.Fatal(err)
	}
	tr := fixture.Transform
	spec := cog.Spec{
		Width: fixture.Cols, Height: fixture.Rows, Bands: 1, BlockSize: 32,
		DataType: "float32", EPSG: 4326, NoData: math.NaN(),
		Transform: [6]float64{tr[2], tr[0], tr[1], tr[5], tr[3], tr[4]},
		Overviews: cog.Overviews{Mode: cog.OverviewsNone},
	}
	writeErr := cog.Write(ctx, cog.NewFileOutput(f), spec, warpFixtureCOG{cols: fixture.Cols, data: values})
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("write COG: %v, close: %v", writeErr, closeErr)
	}

	ds, err := cogsrc.Open(ctx, zarr.NewLocalStore(dir), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
	raster, err := source.NewRaster(ctx, ds, cogsrc.DataName, &source.RasterOptions{Frame: &frame})
	if err != nil {
		t.Fatal(err)
	}
	db, err := utmdb.Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	layer := utmdb.Layer{
		Name: "dem", DataType: "float32", Units: "m", Native: space.M500, VerticalDatum: frame.Vertical,
		Zones: []space.Zone{32, 33}, SpatialChunk: 250,
	}
	if err := db.CreateLayer(ctx, layer); err != nil {
		t.Fatal(err)
	}
	res, err := db.Update(ctx, nil, utmdb.Patch{Layer: layer.Name, Source: raster})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := db.Reader(ctx, icechunk.AtBranch(db.Branch))
	if err != nil {
		t.Fatal(err)
	}

	for _, target := range fixture.Targets {
		if target.Kernel != "bilinear" {
			continue
		}
		t.Run(target.Zone, func(t *testing.T) {
			w := target.window(t)
			if res.Chunks[w.Zone] == 0 {
				t.Fatal("the COG wrote no chunks to the zone")
			}
			target.check(t, reader, layer.Name, w, 0.05)
		})
	}
}

// gdalWarp is a window gdalwarp warped a source onto, as consistency/record.py
// records it.
type gdalWarp struct {
	Kernel, Zone, Level, File string
	X0, Y1                    float64
	Size                      int
}

// window returns the window of the zone's array gdalwarp filled.
func (g gdalWarp) window(t *testing.T) space.Window {
	t.Helper()
	z, err := space.ParseZone(g.Zone)
	if err != nil {
		t.Fatal(err)
	}
	level, err := space.ParseLevel(g.Level)
	if err != nil {
		t.Fatal(err)
	}
	layout := space.Layout{Zone: z, Level: level}
	half := level.Cell() / 2
	row, col, ok := layout.CellOf(g.X0+half, g.Y1-half)
	if !ok {
		t.Fatal("GDAL target falls outside the zone array")
	}
	if layout.XEdge(col) != g.X0 || layout.YEdge(row) != g.Y1 {
		t.Fatalf("GDAL target (%g, %g) isn't on the edges of %s cells", g.X0, g.Y1, level)
	}
	size := uint64(g.Size)
	return space.Window{Zone: z, Level: level, Row: row, Col: col, Rows: size, Cols: size}
}

// check compares the values r reads in w with gdalwarp's, among the cells the
// zone holds: the mean and standard deviation of the differences where both
// have a value, which may be at most sd, and the cells only one of them has.
// It returns the number of cells with different validity masks.
func (g gdalWarp) check(t *testing.T, r *utmdb.Reader, layer string, w space.Window, sd float64) int {
	t.Helper()
	piece, err := r.ReadWindow(t.Context(), layer, w, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", g.File))
	if err != nil {
		t.Fatal(err)
	}
	got := piece.Float64s()
	if len(want) != len(got)*4 {
		t.Fatalf("got %d cells for %d bytes of GDAL results", len(got), len(want))
	}
	held := make([]bool, len(got))
	for i := range held {
		held[i] = true
	}
	w.ClearUnheld(held)

	both, differentMask := 0, 0
	var sum, squares float64
	for i, v := range got {
		wantValue := float64(math.Float32frombits(binary.LittleEndian.Uint32(want[i*4:])))
		expected := held[i] && !math.IsNaN(wantValue)
		present := !math.IsNaN(v)
		if present != expected {
			differentMask++
		} else if present {
			d := v - wantValue
			sum += d
			squares += d * d
			both++
		}
	}
	if both < 1000 {
		t.Fatalf("only %d populated cells in common with GDAL", both)
	}
	mean := sum / float64(both)
	spread := math.Sqrt(squares/float64(both) - mean*mean)
	t.Logf("%d cells: mean %.5f, standard deviation %.5f, mismatched masks %d", both, mean, spread, differentMask)
	if math.Abs(mean) > 0.01 || spread > sd || differentMask > both/50 {
		t.Errorf("%d cells: mean %g, standard deviation %g, mismatched masks %d", both, mean, spread, differentMask)
	}
	return differentMask
}
