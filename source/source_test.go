package source

import (
	"errors"
	"math"
	"testing"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
	zarr "github.com/solomonsealed/zarr-go"
)

// A raster that goes all the way around covers every longitude. For some
// numbers of columns, such as 8,820 from 0°, their widths add up to a little
// less than 360°.
func TestGlobalBounds(t *testing.T) {
	for _, cols := range []int{720, 8820, 18540, 21600} {
		d := 360 / float64(cols)
		for _, west := range []float64{-180, -180 - d/2, 0, -d / 2} {
			for _, n := range []int{cols, cols + 1} { // the last column may repeat the first
				vals, err := zarr.FromSlice([]uint64{1, uint64(n)}, make([]float32, n))
				if err != nil {
					t.Fatal(err)
				}
				a := &Array{Values: vals, CRS: space.LonLatCRS(), Transform: geozarr.Affine{d, 0, west, 0, -d, 10}}
				b, err := a.Bounds(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if math.Abs(b.West+180) > 1e-9 || math.Abs(b.East-180) > 1e-9 {
					t.Errorf("%d columns from %g: %g to %g", n, west, b.West, b.East)
				}
			}
		}
	}
}

// fineRaster opens rough ground with holes of 12 x 12 cells as a raster.
func fineRaster(t *testing.T, crs *geozarr.CRS, x0, y1, dx, dy float64, rows, cols int, opts RasterOptions) *Raster {
	t.Helper()
	xs, ys, vals := make([]float64, cols), make([]float64, rows), make([]float32, rows*cols)
	for i := range xs {
		xs[i] = x0 + (float64(i)+0.5)*dx
	}
	for i := range ys {
		ys[i] = y1 - (float64(i)+0.5)*dy
	}
	for i := range vals {
		row, col := i/cols, i%cols
		vals[i] = float32(500 + 40*math.Sin(float64(row)/9)*math.Cos(float64(col)/7))
		if row/12%7 == 2 && col/12%6 == 3 {
			vals[i] = float32(math.NaN())
		}
	}
	xa, _ := zarr.FromSlice([]uint64{uint64(cols)}, xs)
	ya, _ := zarr.FromSlice([]uint64{uint64(rows)}, ys)
	va, _ := zarr.FromSlice([]uint64{uint64(rows), uint64(cols)}, vals)
	store := zarr.NewMemoryStore()
	err := geozarr.Write(t.Context(), store, "", &geozarr.DatasetSpec{Variables: []*geozarr.VariableSpec{
		{Name: "x", Dims: []string{"x"}, Data: &geozarr.Data{Values: xa}},
		{Name: "y", Dims: []string{"y"}, Data: &geozarr.Data{Values: ya}},
		{Name: "dem", Dims: []string{"y", "x"}, Data: &geozarr.Data{Values: va}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := geozarr.Open(t.Context(), geozarr.StoreSource(store), "")
	if err != nil {
		t.Fatal(err)
	}
	opts.CRS = crs
	s, err := NewRaster(t.Context(), ds, "dem", &opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A window over more raster cells than one read may hold is filled in pieces,
// with the same cells as a whole.
func TestFillInPieces(t *testing.T) {
	zone := space.Zone(32)
	w := space.Window{Zone: zone, Level: space.M25, Row: 210_000, Col: 16_100, Rows: 50, Cols: 70}
	g := w.Grid()
	west, north := g.Transform[2], g.Transform[5]
	degrees := space.LonLatCRS()
	lon, lat, err := zone.CRS().Inverse(west, north)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		open func(RasterOptions) *Raster
		// How many cells may differ, because a piece maps its own cells to the
		// raster, and how much their values may.
		cells int
		off   float64
	}{
		{"same zone", func(o RasterOptions) *Raster {
			return fineRaster(t, zone.CRS(), west+311.3, north-206.2, 5, 5, 220, 350, o)
		}, 0, 1e-6},
		{"degrees", func(o RasterOptions) *Raster {
			return fineRaster(t, degrees, lon-0.001, lat+0.001, 7e-5, 5e-5, 300, 380, o)
		}, 40, 0.05},
	} {
		for _, k := range []warp.Kernel{warp.Bilinear, warp.Nearest, warp.Mode} {
			whole, filled := make([]float64, w.Len()), make([]bool, w.Len())
			if err := c.open(RasterOptions{Kernel: k}).Fill(t.Context(), w, whole, filled); err != nil {
				t.Fatal(err)
			}
			for _, limit := range []int{30_000, 300} {
				s := c.open(RasterOptions{Kernel: k, MaxCells: limit})
				if err := s.fill(t.Context(), w, make([]float64, w.Len()), make([]bool, w.Len())); !errors.Is(err, warp.ErrTooLarge) {
					t.Fatalf("%s: one read of %d cells is enough: %v", c.name, limit, err)
				}
				values, valid := make([]float64, w.Len()), make([]bool, w.Len())
				for i := range values {
					values[i] = -1 // stays where the raster has no answer
				}
				if err := s.Fill(t.Context(), w, values, valid); err != nil {
					t.Fatalf("%s, kernel %v, %d cells: %v", c.name, k, limit, err)
				}
				n, differ := 0, 0
				for i := range values {
					if filled[i] {
						n++
					}
					switch {
					case valid[i] != filled[i], !valid[i] && values[i] != -1:
						t.Fatalf("%s, kernel %v, %d cells: cell %d is %g, %t, want %g, %t", c.name, k, limit, i, values[i], valid[i], whole[i], filled[i])
					case valid[i] && math.Abs(values[i]-whole[i]) > c.off:
						differ++
					}
				}
				if n < w.Len()/3 || n == w.Len() || differ > c.cells {
					t.Errorf("%s, kernel %v, %d cells: %d of %d cells differ", c.name, k, limit, differ, n)
				}
			}
		}
	}

	// One cell lies over 25 raster cells, and bilinear sampling needs some around them.
	s := fineRaster(t, zone.CRS(), west, north, 5, 5, 400, 600, RasterOptions{MaxCells: 30})
	if err := s.Fill(t.Context(), w, make([]float64, w.Len()), make([]bool, w.Len())); !errors.Is(err, warp.ErrTooLarge) {
		t.Errorf("a cell that needs more than the limit: %v", err)
	}
}
