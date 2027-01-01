package warp

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"sort"
	"testing"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/space"
)

func floats32(t *testing.T, path string) []float64 {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]float64, len(raw)/4)
	for i := range out {
		out[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:])))
	}
	return out
}

func memoryRaster(g space.Grid, vals []float64) *Raster {
	return &Raster{Grid: g, Read: func(_ context.Context, row, col, rows, cols int) ([]float64, error) {
		out := make([]float64, rows*cols)
		for i := range rows {
			copy(out[i*cols:(i+1)*cols], vals[(row+i)*g.Cols+col:])
		}
		return out, nil
	}}
}

// gdalwarp's answers, recorded by consistency/record.py with exact transforms:
// the same check utm makes of itself.
func TestAgainstGdalwarp(t *testing.T) {
	raw, err := os.ReadFile("../consistency/testdata/warp.json")
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Rows, Cols int
		Transform  [6]float64
		Targets    []struct {
			Kernel, Zone, Level, File string
			X0, Y1                    float64
			Size                      int
		}
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	src := floats32(t, "../consistency/testdata/warp_source.bin")
	r := memoryRaster(space.Grid{CRS: space.LonLatCRS(), Transform: geozarr.Affine(meta.Transform), Rows: meta.Rows, Cols: meta.Cols}, src)
	for _, c := range meta.Targets {
		want := floats32(t, "../consistency/testdata/"+c.File)
		z, err := space.ParseZone(c.Zone)
		if err != nil {
			t.Fatal(err)
		}
		lv, err := space.ParseLevel(c.Level)
		if err != nil {
			t.Fatal(err)
		}
		cell := lv.Cell()
		g := space.Grid{CRS: z.CRS(), Transform: geozarr.Affine{cell, 0, c.X0, 0, -cell, c.Y1}, Rows: c.Size, Cols: c.Size}
		k := Bilinear
		if c.Kernel == "nearest" {
			k = Nearest
		}
		dst := make([]float64, c.Size*c.Size)
		valid := make([]bool, len(dst))
		if err := Fill(context.Background(), r, k, g, nil, dst, valid); err != nil {
			t.Fatal(err)
		}
		var diffs []float64
		onlyOurs, onlyTheirs, both := 0, 0, 0
		sum, sumSq := 0.0, 0.0
		for i := range dst {
			w := !math.IsNaN(want[i])
			switch {
			case valid[i] && w:
				d := dst[i] - want[i]
				diffs = append(diffs, math.Abs(d))
				sum += d
				sumSq += d * d
				both++
			case valid[i]:
				onlyOurs++
			case w:
				onlyTheirs++
			}
		}
		sort.Float64s(diffs)
		mean, sd := sum/float64(both), math.Sqrt(sumSq/float64(both)-sum*sum/float64(both*both))
		t.Logf("%s zone %s: %d cells, mean %.5f sd %.5f median |d| %.5f max |d| %.5f; only ours %d, only GDAL's %d",
			c.Kernel, c.Zone, both, mean, sd, diffs[len(diffs)/2], diffs[len(diffs)-1], onlyOurs, onlyTheirs)
		if both < 1000 {
			t.Errorf("only %d cells compared", both)
		}
		switch c.Kernel {
		case "nearest":
			// Both take a source cell: they differ only where a centre falls
			// within rounding of a pixel edge.
			if diffs[len(diffs)*99/100] > 1e-3 {
				t.Errorf("nearest p99 |d| = %g", diffs[len(diffs)*99/100])
			}
		default:
			if math.Abs(mean) > 0.01 || sd > 0.05 {
				t.Errorf("bilinear mean %g sd %g", mean, sd)
			}
		}
		if onlyOurs+onlyTheirs > both/50 {
			t.Errorf("no-data differs on %d + %d cells", onlyOurs, onlyTheirs)
		}
	}
}

func lonLatGrid(west, north, d float64, rows, cols int) space.Grid {
	return space.Grid{CRS: space.LonLatCRS(), Transform: geozarr.Affine{d, 0, west, 0, -d, north}, Rows: rows, Cols: cols}
}

// surface is smooth all around, for rasters whose edges a window crosses.
func surface(lon, lat float64) float64 {
	return 100*math.Sin(lon*math.Pi/180) + 50*math.Cos(lat*math.Pi/180)
}

// surfaceRaster holds surface in columns d apart, eastward from west, or the
// same ones the other way round.
func surfaceRaster(west, d float64, cols int, eastward bool) *Raster {
	g := lonLatGrid(west, 5, d, 20, cols)
	if !eastward {
		g.Transform[0], g.Transform[2] = -d, west+d*float64(cols)
	}
	vals := make([]float64, g.Rows*g.Cols)
	for i := range vals {
		vals[i] = surface(g.Centre(i/g.Cols, i%g.Cols))
	}
	return memoryRaster(g, vals)
}

// A global raster wraps: a window across its edge reads both sides, wherever
// its columns start, at the antimeridian or at Greenwich, and whether its last
// column repeats the first or not.
func TestAcrossTheAntimeridian(t *testing.T) {
	for _, c := range []struct {
		name  string
		first float64 // longitude of the first column's centre
		d     float64
		cols  int
	}{
		{"-180 to 180, centres inside", -179.75, 0.5, 720},
		{"0 to 360, centres inside", 0.25, 0.5, 720},
		{"-180 to 179.5", -180, 0.5, 720},
		{"0 to 359.5", 0, 0.5, 720},
		{"-180 to 180, the last repeats the first", -180, 0.5, 721},
		{"0 to 360, the last repeats the first", 0, 0.5, 721},
		{"-180 to 180.5, two repeat", -180, 0.5, 722},
		{"514 columns of 0.7°, 514.29 a turn", -180, 0.7, 514},
		{"515 columns of 0.7°, 514.29 a turn", 0, 0.7, 515},
		{"1029 columns of 0.35°, 1028.57 a turn", -180, 0.35, 1029},
	} {
		for _, eastward := range []bool{true, false} {
			r := surfaceRaster(c.first-c.d/2, c.d, c.cols, eastward)
			for _, at := range []struct {
				zone space.Zone
				lon  float64
			}{{1, 180}, {60, 180}, {30, 0}, {31, 0}} {
				x, y, err := at.zone.CRS().Forward(at.lon, 0.25)
				if err != nil {
					t.Fatal(err)
				}
				row, col, ok := space.Layout{Zone: at.zone, Level: space.KM1}.CellOf(x, y)
				if !ok {
					t.Fatal("outside")
				}
				// A degree on either side.
				w := space.Window{Zone: at.zone, Level: space.KM1, Row: row - 20, Col: col - 111, Rows: 40, Cols: 222}
				grid := w.Grid()
				dst, valid := make([]float64, w.Len()), make([]bool, w.Len())
				if err := Fill(context.Background(), r, Bilinear, grid, nil, dst, valid); err != nil {
					t.Fatal(err)
				}
				for i := range dst {
					lon, lat, _ := grid.CRS.Inverse(grid.Centre(i/grid.Cols, i%grid.Cols))
					if want := surface(lon, lat); !valid[i] || math.Abs(dst[i]-want) > 0.01 {
						t.Fatalf("%s (eastward %v), zone %s at %g, %g: %g (valid %v), want %g", c.name, eastward, at.zone, lon, lat, dst[i], valid[i], want)
					}
				}
			}
		}
	}
}

// A raster that lacks columns of the circle doesn't close: the gap stays empty,
// also beside its edges, and what lies beyond it is in its place.
func TestAlmostGlobal(t *testing.T) {
	for _, c := range []struct {
		d    float64
		cols int
	}{{0.5, 719}, {0.7, 513}, {0.35, 1027}} { // 720, 514.29 and 1028.57 a turn
		for _, west := range []float64{-180, 0} {
			for _, eastward := range []bool{true, false} {
				r := surfaceRaster(west, c.d, c.cols, eastward)
				middle := west + (360+c.d*float64(c.cols))/2 // of the gap
				half := west + 360 - middle
				for _, z := range []space.Zone{space.ZoneOf(middle-half-1, 0), space.ZoneOf(middle+half+1, 0)} {
					x, y, _ := z.CRS().Forward(space.WrapLon(middle), 0)
					row, col, _ := space.Layout{Zone: z, Level: space.KM1}.CellOf(x, y)
					w := space.Window{Zone: z, Level: space.KM1, Row: row - 20, Col: col - 150, Rows: 40, Cols: 300}
					grid := w.Grid()
					dst, valid := make([]float64, w.Len()), make([]bool, w.Len())
					if err := Fill(context.Background(), r, Bilinear, grid, nil, dst, valid); err != nil {
						t.Fatal(err)
					}
					for i := range dst {
						lon, lat, _ := grid.CRS.Inverse(grid.Centre(i/grid.Cols, i%grid.Cols))
						in := math.Abs(space.WrapLon(lon-middle)) - half // from the raster's edge
						if math.Abs(in) < 1e-3 {
							continue
						}
						// The outer half of the last column has its value.
						if valid[i] != (in > 0) || in > c.d/2 && math.Abs(dst[i]-surface(lon, lat)) > 0.01 {
							t.Fatalf("%d columns of %g° from %g (eastward %v), zone %s at %g: %g (valid %v), want %g if %v", c.cols, c.d, west, eastward, z, lon, dst[i], valid[i], surface(lon, lat), in > 0)
						}
					}
				}
			}
		}
	}
}

// A raster that doesn't wrap has nothing past its edges, which fall half a cell
// beyond its outermost centres.
func TestRasterEdge(t *testing.T) {
	g := lonLatGrid(14, 10, 0.1, 20, 20) // 14..16°E, 8..10°N
	vals := make([]float64, 400)
	for i := range vals {
		vals[i] = 7
	}
	r := memoryRaster(g, vals)
	w := space.Window{Zone: 33, Level: space.KM1, Rows: 400, Cols: 400}
	x, y, _ := space.Zone(33).CRS().Forward(15, 9)
	cr, cc, _ := w.Layout().CellOf(x, y)
	w.Row, w.Col = cr-200, cc-200
	grid := w.Grid()
	dst := make([]float64, w.Len())
	valid := make([]bool, w.Len())
	if err := Fill(context.Background(), r, Bilinear, grid, nil, dst, valid); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for i := range dst {
		cx, cy := grid.Centre(i/grid.Cols, i%grid.Cols)
		lon, lat, _ := grid.CRS.Inverse(cx, cy)
		inside := lon > 14 && lon < 16 && lat > 8 && lat < 10
		onEdge := math.Abs(lon-14) < 0.02 || math.Abs(lon-16) < 0.02 || math.Abs(lat-8) < 0.02 || math.Abs(lat-10) < 0.02
		if onEdge {
			continue
		}
		checked++
		if valid[i] != inside {
			t.Fatalf("cell at %g, %g: valid %v", lon, lat, valid[i])
		}
		if valid[i] && math.Abs(dst[i]-7) > 1e-9 {
			t.Fatalf("value %g", dst[i])
		}
	}
	if checked == 0 {
		t.Fatal("nothing checked")
	}
}

// Where pixels coincide there is no interpolation: Sentinel-2's lattice in a
// southern 327xx tile lands exactly on the grid, shifted by 10,000 km.
func TestAlignedCopy(t *testing.T) {
	crs, err := geozarr.CRSFromCode("EPSG:32734")
	if err != nil {
		t.Fatal(err)
	}
	const size = 60
	g := space.Grid{CRS: crs, Transform: geozarr.Affine{10, 0, 199980, 0, -10, 6300040}, Rows: size, Cols: size}
	vals := make([]float64, size*size)
	rng := uint64(88172645463325252)
	for i := range vals {
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		vals[i] = float64(rng % 10000)
	}
	r := memoryRaster(g, vals)
	l := space.Layout{Zone: 34, Level: space.M10}
	row, col, ok := l.CellOf(199980+5, 6300040-10_000_000-5)
	if !ok {
		t.Fatal("outside")
	}
	w := space.Window{Zone: 34, Level: space.M10, Row: row, Col: col, Rows: size, Cols: size}
	dst := make([]float64, w.Len())
	valid := make([]bool, w.Len())
	if err := Fill(context.Background(), r, Bilinear, w.Grid(), nil, dst, valid); err != nil {
		t.Fatal(err)
	}
	for i := range vals {
		if !valid[i] || dst[i] != vals[i] {
			t.Fatalf("cell %d: %g (valid %v), want exactly %g", i, dst[i], valid[i], vals[i])
		}
	}
}

// A raster finer than the cell is averaged, or for classes takes the commonest.
func TestSupersampling(t *testing.T) {
	crs := space.Zone(33).CRS()
	// 10 m raster under a 50 m grid, in the same CRS.
	const size = 100
	g := space.Grid{CRS: crs, Transform: geozarr.Affine{10, 0, 500000, 0, -10, 5000000}, Rows: size, Cols: size}
	vals := make([]float64, size*size)
	for r := range size {
		for c := range size {
			vals[r*size+c] = float64(c%5) * 10
		}
	}
	dstGrid := space.Grid{CRS: crs, Transform: geozarr.Affine{50, 0, 500000, 0, -50, 5000000}, Rows: 10, Cols: 10}
	r := memoryRaster(g, vals)
	dst := make([]float64, 100)
	valid := make([]bool, 100)
	if err := Fill(context.Background(), r, Bilinear, dstGrid, nil, dst, valid); err != nil {
		t.Fatal(err)
	}
	// 5 sub-samples per axis land on the five columns: their mean is 20.
	for i := range dst {
		if i%10 > 0 && i%10 < 9 && i/10 > 0 && i/10 < 9 && (!valid[i] || math.Abs(dst[i]-20) > 1e-6) {
			t.Fatalf("cell %d: %g (valid %v), want 20", i, dst[i], valid[i])
		}
	}
	for i := range vals {
		vals[i] = 3
	}
	for r := range size {
		for c := range size {
			if c%5 == 0 && r%5 == 0 {
				vals[r*size+c] = 9
			}
		}
	}
	clear(valid)
	if err := Fill(context.Background(), memoryRaster(g, vals), Mode, dstGrid, nil, dst, valid); err != nil {
		t.Fatal(err)
	}
	for i := range dst {
		if i%10 > 0 && i%10 < 9 && i/10 > 0 && i/10 < 9 && (!valid[i] || dst[i] != 3) {
			t.Fatalf("mode at cell %d: %g (valid %v), want 3", i, dst[i], valid[i])
		}
	}
}

// A window over a pole sees every longitude of a global raster.
func TestOverThePole(t *testing.T) {
	const d = 0.25
	g := lonLatGrid(-180, 90, d, 60, 1440) // down to 75°N
	vals := make([]float64, g.Rows*g.Cols)
	surface := func(lon, lat float64) float64 {
		sl, cl := math.Sincos(lon * math.Pi / 180)
		sp, cp := math.Sincos(lat * math.Pi / 180)
		return 500*cp*cl + 300*cp*sl + 100*sp
	}
	for r := range g.Rows {
		for c := range g.Cols {
			vals[r*g.Cols+c] = surface(-180+(float64(c)+0.5)*d, 90-(float64(r)+0.5)*d)
		}
	}
	r := memoryRaster(g, vals)
	row, col, ok := space.Layout{Zone: space.UPSNorth, Level: space.KM1}.CellOf(2_000_000, 2_000_000)
	if !ok {
		t.Fatal("outside")
	}
	w := space.Window{Zone: space.UPSNorth, Level: space.KM1, Row: row - 100, Col: col - 100, Rows: 200, Cols: 200}
	grid := w.Grid()
	dst := make([]float64, w.Len())
	valid := make([]bool, w.Len())
	if err := Fill(context.Background(), r, Bilinear, grid, nil, dst, valid); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for i := range dst {
		cx, cy := grid.Centre(i/grid.Cols, i%grid.Cols)
		lon, lat, err := grid.CRS.Inverse(cx, cy)
		if err != nil {
			t.Fatal(err)
		}
		if lat > 90-d { // above the first row of centres the raster has no neighbour
			continue
		}
		if !valid[i] {
			t.Fatalf("cell %d at %g, %g invalid", i, lon, lat)
		}
		checked++
		if math.Abs(dst[i]-surface(lon, lat)) > 0.1 {
			t.Fatalf("cell %d at %g, %g: %g, want %g", i, lon, lat, dst[i], surface(lon, lat))
		}
	}
	if checked < 30000 {
		t.Errorf("only %d cells checked", checked)
	}
}

// A pole is infinitely far from a raster on the other one's stereographic
// projection. A grid from pole to pole still gets what the raster holds, and
// with a mask it reads only what the cells of the mask need.
func TestFromPoleToPole(t *testing.T) {
	const d = 3.0
	world := lonLatGrid(-180, 90, d, 60, 120)
	for _, z := range []space.Zone{space.UPSNorth, space.UPSSouth} {
		const size, cell = 200, 20_000.0
		g := space.Grid{CRS: z.CRS(), Transform: geozarr.Affine{cell, 0, 0, 0, -cell, size * cell}, Rows: size, Cols: size}
		vals := make([]float64, size*size)
		for i := range vals {
			x, y := g.Centre(i/size, i%size)
			vals[i] = math.Sin(x/300_000) + math.Cos(y/200_000)
		}
		r := memoryRaster(g, vals)
		read, cells := r.Read, 0
		r.Read = func(ctx context.Context, row, col, rows, cols int) ([]float64, error) {
			cells += rows * cols
			return read(ctx, row, col, rows, cols)
		}
		mask := make([]bool, world.Rows*world.Cols)
		for i := range mask {
			mask[i] = space.ZoneOf(world.Centre(i/world.Cols, i%world.Cols)) == z
		}
		for _, k := range []Kernel{Bilinear, Nearest, Mode} {
			all, allValid := make([]float64, len(mask)), make([]bool, len(mask))
			if err := Fill(t.Context(), r, k, world, nil, all, allValid); err != nil {
				t.Fatal(err)
			}
			dst, valid := make([]float64, len(mask)), make([]bool, len(mask))
			cells = 0
			if err := Fill(t.Context(), r, k, world, mask, dst, valid); err != nil {
				t.Fatal(err)
			}
			// The caps are 67 and 112 cells wide.
			if cells > 125*125 {
				t.Errorf("zone %s, kernel %d: %d of %d cells read", z, k, cells, len(vals))
			}
			for i, in := range mask {
				if !in {
					continue
				}
				// The cell by itself is a grid that doesn't reach the other pole.
				want, ok := []float64{0}, []bool{false}
				one := lonLatGrid(-180+d*float64(i%world.Cols), 90-d*float64(i/world.Cols), d, 1, 1)
				if err := Fill(t.Context(), r, k, one, nil, want, ok); err != nil || !ok[0] {
					t.Fatal(err, ok)
				}
				if !allValid[i] || !valid[i] || all[i] != want[0] || dst[i] != want[0] {
					t.Fatalf("zone %s, kernel %d, cell %d: %g (valid %v), with a mask %g (valid %v), want %g", z, k, i, all[i], allValid[i], dst[i], valid[i], want[0])
				}
			}
		}
	}
}

func TestReadLimit(t *testing.T) {
	g := lonLatGrid(14, 10, 0.0001, 20000, 20000)
	r := &Raster{Grid: g, MaxCells: 100, Read: func(context.Context, int, int, int, int) ([]float64, error) {
		t.Fatal("read past the limit")
		return nil, nil
	}}
	w := space.Window{Zone: 33, Level: space.KM1, Rows: 2, Cols: 2}
	x, y, _ := space.Zone(33).CRS().Forward(15, 9)
	w.Row, w.Col, _ = w.Layout().CellOf(x, y)
	dst := make([]float64, 4)
	if err := Fill(context.Background(), r, Bilinear, w.Grid(), nil, dst, make([]bool, 4)); err == nil {
		t.Error("no error")
	}
}

// Most samples take a short cut, which must give the same bits as looking at
// each of the four cells: at the edges of a block, next to cells without data,
// on the lines between cells, and in a raster that wraps around the globe.
func TestBilinearShortCut(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	plain := func(b *block, u, v float64) (float64, bool) {
		fu, fv := math.Floor(u), math.Floor(v)
		fx, fy := u-fu, v-fv
		sum, weight := 0.0, 0.0
		for i, w := range [4]float64{float64((1 - fx) * (1 - fy)), float64(fx * (1 - fy)), float64((1 - fx) * fy), float64(fx * fy)} {
			if s := b.at(int(fv)+i/2, int(fu)+i%2); w != 0 && !math.IsNaN(s) {
				sum += s * w
				weight += w
			}
		}
		if weight < 0.5 {
			return 0, false
		}
		return sum / weight, true
	}
	const rows, cols = 7, 12
	for _, period := range []int{0, cols - 2, cols, cols + 3} {
		for _, holes := range []float64{0, 0.05, 0.6} {
			b := &block{row: 40, col: 5, rows: rows, cols: cols, period: period, data: make([]float64, rows*cols), f: &mapping{}}
			for i := range b.data {
				switch b.data[i] = rng.NormFloat64() * 1000; {
				case rng.Float64() < holes:
					b.data[i] = math.NaN()
				case i%5 == 0:
					b.data[i] = math.Copysign(0, -1)
				}
			}
			for range 100_000 {
				u, v := 3+rng.Float64()*(cols+4), 38+rng.Float64()*(rows+4)
				switch rng.IntN(8) {
				case 0:
					u = math.Floor(u)
				case 1:
					v = math.Floor(v)
				case 2:
					u, v = math.Floor(u), math.Floor(v)
				}
				got, ok := b.bilinear(u, v)
				want, valid := plain(b, u, v)
				if ok != valid || math.Float64bits(got) != math.Float64bits(want) {
					t.Fatalf("period %d, holes %v: %v, %v is %v, %v, want %v, %v", period, holes, u, v, got, ok, want, valid)
				}
			}
		}
	}
}

// Cells that are much larger than the raster's, such as 10 km ones over a raster
// of 1 km, take many samples but few projections: neighbours share positions, and
// samples are interpolated between them. The values are those of samples at exact
// positions, next to a pole too.
func TestLargeCells(t *testing.T) {
	laea := func(lon, lat float64) *geozarr.CRS {
		crs, err := geozarr.ParseProjString(fmt.Sprintf("+proj=laea +lon_0=%g +lat_0=%g +ellps=WGS84", lon, lat))
		if err != nil {
			t.Fatal(err)
		}
		return crs
	}
	// Waves of 20 km on a raster of a tenth of a degree at most.
	wave := func(x, y float64) float64 { return 100 * math.Sin(x/3) * math.Cos(y/4) }
	for _, c := range []struct {
		name    string
		raster  space.Grid
		crs     *geozarr.CRS
		size    float64
		kernel  Kernel
		perCell float64 // projections at most
		off     float64 // difference in the values at most, of 200
	}{
		{"zone", space.Grid{CRS: space.Zone(32).CRS(), Transform: geozarr.Affine{1000, 0, 100_000, 0, -1000, 5_900_000}, Rows: 800, Cols: 800}, laea(9, 50), 10_000, Bilinear, 8, 1e-4},
		{"zone, mode", space.Grid{CRS: space.Zone(32).CRS(), Transform: geozarr.Affine{1000, 0, 100_000, 0, -1000, 5_900_000}, Rows: 800, Cols: 800}, laea(9, 50), 7_000, Mode, 8, 0},
		{"degrees", space.Grid{CRS: space.LonLatCRS(), Transform: geozarr.Affine{0.02, 0, 0, 0, -0.02, 56}, Rows: 600, Cols: 900}, laea(9, 50), 10_000, Bilinear, 8, 1e-4},
		{"pole", space.Grid{CRS: space.LonLatCRS(), Transform: geozarr.Affine{0.1, 0, -180, 0, -0.1, 90}, Rows: 400, Cols: 3600}, laea(0, 90), 50_000, Bilinear, 60, 0.05},
	} {
		vals := make([]float64, c.raster.Rows*c.raster.Cols)
		for i := range vals {
			row, col := i/c.raster.Cols, i%c.raster.Cols
			vals[i] = wave(float64(row), float64(min(col, c.raster.Cols-col))) // the same at both ends
			if row/20%5 == 2 && col/20%5 == 3 {
				vals[i] = math.NaN()
			}
			if c.kernel == Mode {
				vals[i] = math.Round(vals[i] / 50)
			}
		}
		r := memoryRaster(c.raster, vals)
		calls := 0
		r.Shift = func(lon, lat float64) (float64, float64, bool) { calls++; return lon, lat, true }
		const n = 40
		g := space.Grid{CRS: c.crs, Transform: geozarr.Affine{c.size, 0, -c.size * n / 2, 0, -c.size, c.size * n / 2}, Rows: n, Cols: n}
		dst, valid := make([]float64, n*n), make([]bool, n*n)
		if err := Fill(t.Context(), r, c.kernel, g, nil, dst, valid); err != nil {
			t.Fatal(err)
		}
		perCell := float64(calls) / (n * n)

		// The same with every sample projected.
		f, err := newMapping(r, g)
		if err != nil {
			t.Fatal(err)
		}
		b := &block{f: f, rows: c.raster.Rows, cols: c.raster.Cols, period: f.period, data: vals}
		cells, differ, worst := 0, 0, 0.0
		for i := range dst {
			row, col := i/n, i%n
			d, ok := f.derivsAt(float64(col)+0.5, float64(row)+0.5)
			if !ok {
				t.Fatalf("%s: no derivatives at %d, %d", c.name, row, col)
			}
			nx, ny := d.subsamples()
			if nx*ny < 9 {
				t.Fatalf("%s: a cell takes only %d x %d samples", c.name, nx, ny)
			}
			sum, count, all := 0.0, 0, []float64(nil)
			for k := range nx * ny {
				u, v, _ := f.pos(float64(col)+(float64(k%nx)+0.5)/float64(nx), float64(row)+(float64(k/nx)+0.5)/float64(ny))
				if c.kernel == Mode {
					if z := b.nearest(u, v); !math.IsNaN(z) {
						all, count = append(all, z), count+1
					}
				} else if z, ok := b.bilinear(u, v); ok {
					sum, count = sum+z, count+1
				}
			}
			if want := count > 0 && 2*count >= nx*ny; valid[i] != want {
				t.Errorf("%s: cell %d, %d is valid: %t, want %t", c.name, row, col, valid[i], want)
				continue
			} else if !want {
				continue
			}
			cells++
			if c.kernel == Mode {
				if dst[i] != commonest(all) {
					differ++ // a sample on the other side of an edge can decide
				}
				continue
			}
			worst = max(worst, math.Abs(dst[i]-sum/float64(count)))
		}
		if cells < n*n/2 || worst > c.off || differ > cells/100 || perCell > c.perCell {
			t.Errorf("%s: %d cells, off by %.2g, %d other modes, %.1f projections a cell", c.name, cells, worst, differ, perCell)
		}
	}
}
