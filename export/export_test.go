package export_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sync"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/export"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

var ctx = context.Background()

func surface(lon, lat float64) float64 {
	sl, cl := math.Sincos(lon * math.Pi / 180)
	sp, cp := math.Sincos(lat * math.Pi / 180)
	return 100*cp*cl + 200*cp*sl + 300*sp
}

// Boxes written in the test grid: north and south of the equator in zone 33,
// and in the north cap.
var (
	north = space.Box{West: 14.8, South: 59.9, East: 15.2, North: 60.1}
	south = space.Box{West: 14.9, South: -30.1, East: 15.1, North: -29.95}
	cap_  = space.Box{West: -0.5, South: 86, East: 0.5, North: 86.1}
)

// grid returns a reader of a grid with an int32 layer, scaled, and a float32 one
// with NaN for no data, with the boxes written and overviews rebuilt. The tests
// share it.
func grid(t *testing.T) *utmdb.Reader {
	t.Helper()
	r, err := shared()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var shared = sync.OnceValues(func() (*utmdb.Reader, error) {
	db, err := utmdb.Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		return nil, err
	}
	zones := []space.Zone{33, space.UPSNorth}
	layers := []utmdb.Layer{
		{Name: "surface", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01, Units: "m",
			LongName: "height of the surface", Native: space.M25, Zones: zones},
		{Name: "plain", DataType: "float32", Native: space.M100, Zones: zones},
	}
	at := func(lon, lat float64) (float64, bool) { return surface(lon, lat), true }
	var patches []utmdb.Patch
	for _, l := range layers {
		if err := db.CreateLayer(ctx, l); err != nil {
			return nil, err
		}
		for _, b := range []space.Box{north, south, cap_} {
			patches = append(patches, utmdb.Patch{Layer: l.Name, Source: source.Func{Box: b, At: at}})
		}
	}
	if _, err := db.Update(ctx, &utmdb.UpdateOptions{Concurrency: 4}, patches...); err != nil {
		return nil, err
	}
	for _, l := range layers {
		if _, err := db.RebuildOverviews(ctx, l.Name, nil); err != nil {
			return nil, err
		}
	}
	return db.Reader(ctx, icechunk.AtBranch("main"))
})

// window returns the window of a box at a level, grown to whole kilometres so
// it can have every overview.
func window(t *testing.T, b space.Box, lv space.Level) space.Window {
	t.Helper()
	w, ok := space.Fit(b, lv)
	if !ok {
		t.Fatalf("%v doesn't fit one zone", b)
	}
	return export.Align(w, space.KM1)
}

// write exports a source and opens the file.
func write(t *testing.T, src *export.Source) (*geotiff.File, zarr.Store) {
	t.Helper()
	var out cog.Buffer
	if err := cog.Write(ctx, &out, src.Spec(), src); err != nil {
		t.Fatal(err)
	}
	st := zarr.NewMemoryStore()
	if err := st.Set(ctx, "export.tif", out.Bytes()); err != nil {
		t.Fatal(err)
	}
	f, err := geotiff.Open(ctx, st, "export.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	return f, st
}

// The acceptance test: a window and its levels pass cog.Validate's full check,
// carry the zone's CRS, the window's transform, the layer's nodata, scale and
// units, and hold the bytes Read returns for the same window at every level.
func TestExport(t *testing.T) {
	r := grid(t)
	overviews := []space.Level{space.M50, space.M100, space.M500, space.KM1}
	for _, c := range []struct {
		name  string
		layer string
		box   space.Box
		level space.Level
		epsg  int
		// northing added to the zone's, for EPSG:327zz
		offset float64
	}{
		{"north", "surface", north, space.M25, 32633, 0},
		{"south of the equator", "surface", south, space.M25, 32733, 10_000_000},
		{"the north cap", "surface", cap_, space.M25, 5041, 0},
		{"float with NaN for no data", "plain", north, space.M100, 32633, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := window(t, c.box, c.level)
			var levels []space.Level
			for _, lv := range overviews {
				if lv > c.level {
					levels = append(levels, lv)
				}
			}
			src, err := export.New(ctx, r, c.layer, w, &export.Options{Levels: levels})
			if err != nil {
				t.Fatal(err)
			}
			f, st := write(t, src)

			rep, err := cog.Validate(ctx, st, "export.tif", &cog.ValidateOptions{Full: true})
			if err != nil {
				t.Fatal(err)
			}
			if !rep.Valid() || len(rep.Warnings) > 0 {
				t.Errorf("not a clean COG: errors %q, warnings %q", rep.Errors, rep.Warnings)
			}

			img := f.Main()
			if img.Width() != int(w.Cols) || img.Height() != int(w.Rows) {
				t.Errorf("%d × %d, want %d × %d", img.Width(), img.Height(), w.Cols, w.Rows)
			}
			if code, _ := img.EPSG(); code != c.epsg {
				t.Errorf("EPSG:%d, want EPSG:%d", code, c.epsg)
			}
			l := w.Layout()
			cell := c.level.Cell()
			want := [6]float64{l.XEdge(w.Col), cell, 0, l.YEdge(w.Row) + c.offset, 0, -cell}
			if gt, _ := img.Transform(); gt != want {
				t.Errorf("geotransform %v, want %v", gt, want)
			}
			nodata, _ := img.NoDataText()
			scale, hasScale := img.Scale(0)
			switch c.layer {
			case "surface":
				if nodata != "-2147483648" {
					t.Errorf("nodata %q", nodata)
				}
				if !hasScale || scale != 0.01 || img.Unit(0) != "m" || img.Description(0) != "height of the surface" {
					t.Errorf("scale %g (%v), unit %q, description %q", scale, hasScale, img.Unit(0), img.Description(0))
				}
			case "plain":
				if nodata != "nan" || hasScale {
					t.Errorf("nodata %q, scale %g (%v)", nodata, scale, hasScale)
				}
			}

			images := append([]*geotiff.Image{img}, img.Overviews()...)
			if len(images) != 1+len(levels) {
				t.Fatalf("%d overviews, want %d", len(images)-1, len(levels))
			}
			valid := 0
			for i, im := range images {
				lw := src.Window(i)
				if im.Width() != int(lw.Cols) || im.Height() != int(lw.Rows) {
					t.Errorf("level %d is %d × %d, want %d × %d", i, im.Width(), im.Height(), lw.Cols, lw.Rows)
					continue
				}
				got, err := im.Read(ctx, geotiff.Window{Width: im.Width(), Height: im.Height()}, nil)
				if err != nil {
					t.Fatal(err)
				}
				p, err := r.ReadWindow(ctx, c.layer, lw, nil)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got.Data, p.Values.Data) {
					t.Errorf("level %d (%s): the file's values differ from Read's", i, lw.Level)
				}
				for _, v := range p.Float64s() {
					if !math.IsNaN(v) {
						valid++
					}
				}
			}
			if valid == 0 {
				t.Error("the window holds no data")
			}
		})
	}
}

// Without Levels, an export stops at the first overview that fits in one
// tile, as GDAL's COG driver does, or at the last its window is aligned with.
func TestDefaultLevels(t *testing.T) {
	r := grid(t)
	w := window(t, north, space.M25)
	if w.Rows <= 512 || w.Cols <= 512 || w.Rows > 1024 || w.Cols > 1024 {
		t.Fatalf("window of %d × %d: the test wants one overview to fit a tile", w.Rows, w.Cols)
	}
	src, err := export.New(ctx, r, "surface", w, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := src.Levels(); len(got) != 1 || got[0] != (cog.Size{Width: int(w.Cols / 2), Height: int(w.Rows / 2)}) {
		t.Errorf("levels %v, want 50m alone", got)
	}

	// One row and one column off the kilometre lattice: no overview at all.
	odd := w
	odd.Row++
	odd.Rows -= 2
	src, err = export.New(ctx, r, "surface", odd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := src.Levels(); got != nil {
		t.Errorf("levels %v, want none", got)
	}
	f, st := write(t, src)
	if n := len(f.Main().Overviews()); n != 0 {
		t.Errorf("the writer built %d overviews", n)
	}
	rep, err := cog.Validate(ctx, st, "export.tif", &cog.ValidateOptions{Full: true})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Valid() {
		t.Errorf("not a COG: %q", rep.Errors)
	}

	// Asked for, an unaligned level fails.
	if _, err := export.New(ctx, r, "surface", odd, &export.Options{Levels: []space.Level{space.M50}}); !errors.Is(err, export.ErrUnaligned) {
		t.Errorf("an unaligned level: %v", err)
	}
	// So does a level off the chain, or out of order.
	for _, levels := range [][]space.Level{{space.M20}, {space.M100, space.M50}, {space.M25}} {
		if _, err := export.New(ctx, r, "surface", w, &export.Options{Levels: levels}); err == nil {
			t.Errorf("levels %v: no error", levels)
		}
	}
	// And a window past the zone's edge.
	rows, _ := w.Layout().Shape()
	past := w
	past.Row = rows - 1
	if _, err := export.New(ctx, r, "surface", past, nil); err == nil {
		t.Error("a window past the edge: no error")
	}
	if _, err := export.New(ctx, r, "surface", space.Window{Zone: 34, Level: space.M25, Rows: 1, Cols: 1}, nil); !errors.Is(err, utmdb.ErrZone) {
		t.Errorf("a zone the layer hasn't: %v", err)
	}
}

func TestAlign(t *testing.T) {
	w := space.Window{Zone: 33, Level: space.M25, Row: 41, Col: 79, Rows: 2, Cols: 2}
	got := export.Align(w, space.KM1)
	if want := (space.Window{Zone: 33, Level: space.M25, Row: 40, Col: 40, Rows: 40, Cols: 80}); got != want {
		t.Errorf("%+v, want %+v", got, want)
	}
	if got := export.Align(w, space.M20); got != w {
		t.Errorf("20 m isn't a multiple of 25 m: %+v", got)
	}
	rows, cols := w.Layout().Shape()
	edge := space.Window{Zone: 33, Level: space.M25, Row: rows - 3, Col: cols - 3, Rows: 3, Cols: 3}
	if got := export.Align(edge, space.KM1); got.Row+got.Rows != rows || got.Col+got.Cols != cols || got.Rows != 40 {
		t.Errorf("at the zone's corner: %+v", got)
	}
}
