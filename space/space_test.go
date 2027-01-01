package space

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"testing"
)

// The tests through TestSquareNames are utm-grid's tests, with its expected
// values, so the two implementations stay on one grid.

func TestPrimaryUsesFloorNotTruncation(t *testing.T) {
	for _, c := range []struct {
		lon, lat float64
		want     Zone
	}{
		{-108.3, 40, 12}, {-123.1, 49.3, 10}, {-180, 0, 1}, {179.999, 0, 60}, {180, 0, 1},
		{10, 84, UPSNorth}, {10, -80.01, UPSSouth}, {10, -80, 32},
	} {
		if got := ZoneOf(c.lon, c.lat); got != c.want {
			t.Errorf("ZoneOf(%g, %g) = %s, want %s", c.lon, c.lat, got, c.want)
		}
	}
}

func TestIDsAndCodes(t *testing.T) {
	zones := Zones()
	if len(zones) != 62 {
		t.Fatalf("%d zones", len(zones))
	}
	for _, z := range zones {
		got, err := ParseZone(z.String())
		if err != nil || got != z {
			t.Errorf("ParseZone(%s) = %v, %v", z, got, err)
		}
		if z.CRS() == nil {
			t.Errorf("%s has no CRS", z)
		}
	}
	if Zone(10).EPSG() != 32610 || UPSNorth.EPSG() != 5041 || UPSSouth.EPSG() != 5042 {
		t.Error("wrong EPSG codes")
	}
	if Zone(10).CentralMeridian() != -123 {
		t.Error("wrong central meridian")
	}
	if _, err := ParseZone("33S"); err == nil {
		t.Error("33S parsed: hemisphere letters are not zone ids")
	}
}

func TestOverlapIsFiveKmPastTheStrip(t *testing.T) {
	z := Zone(10) // -126 .. -120
	deg := func(lat float64) float64 { return OverlapM / ParallelRadius(lat) * 180 / math.Pi }
	for _, lat := range []float64{0, 45, 60, 80} {
		for _, c := range []struct {
			lon  float64
			want bool
		}{
			{-126 - 0.99*deg(lat), true}, {-126 - 1.01*deg(lat), false},
			{-120 + 0.99*deg(lat), true}, {-120 + 1.01*deg(lat), false},
		} {
			if got := z.Holds(c.lon, lat); got != c.want {
				t.Errorf("Holds(%g, %g) = %v", c.lon, lat, got)
			}
		}
	}
	// Zone 1 reaches across the antimeridian.
	if !Zone(1).Holds(179.99, 0) || Zone(1).Holds(179.9, 0) {
		t.Error("zone 1 across the antimeridian")
	}
	// Caps overlap the strips in latitude.
	if !UPSNorth.Holds(0, 83.96) || !Zone(31).Holds(0, 84.04) || Zone(31).Holds(0, 84.1) || !UPSSouth.Holds(0, -79.96) {
		t.Error("caps and strips")
	}
}

func TestEveryPointIsHeldByItsPrimaryZone(t *testing.T) {
	for i := 0; i <= 360; i++ {
		for j := 0; j <= 180; j++ {
			lon, lat := -180+float64(i), -90+float64(j)
			if !ZoneOf(lon, lat).Holds(lon, lat) {
				t.Errorf("%g %g", lon, lat)
			}
		}
	}
}

func TestEverySizeDividesOrIsAMultipleOf100Km(t *testing.T) {
	for _, l := range Levels() {
		sq := uint64(SquareM) * 10
		dm := uint64(l)
		if sq%dm != 0 && dm%sq != 0 {
			t.Errorf("%s", l)
		}
		chunk := dm * ChunkCells
		if sq%chunk != 0 && chunk%sq != 0 {
			t.Errorf("chunk at %s", l)
		}
	}
}

func TestNamesRoundTrip(t *testing.T) {
	var names []string
	for _, l := range Levels() {
		names = append(names, l.String())
		if got, err := ParseLevel(l.String()); err != nil || got != l {
			t.Errorf("ParseLevel(%s) = %v, %v", l, got, err)
		}
	}
	want := []string{"10cm", "50cm", "1m", "2m", "5m", "10m", "20m", "25m", "50m", "100m", "200m", "500m", "1km"}
	if !slices.Equal(names, want) {
		t.Errorf("names = %v", names)
	}
}

func TestParentsFollowTheChain(t *testing.T) {
	for _, c := range []struct {
		l Level
		p Level
		f int
	}{
		{CM10, CM50, 5}, {M1, M5, 5}, {M5, M10, 2}, {M2, M10, 5}, {M20, M100, 5}, {M25, M50, 2}, {M200, KM1, 5},
	} {
		p, f, ok := c.l.Parent()
		if !ok || p != c.p || f != c.f {
			t.Errorf("%s.Parent() = %s, %d, %v", c.l, p, f, ok)
		}
	}
	if _, _, ok := KM1.Parent(); ok {
		t.Error("1km has a parent")
	}
	if got := M25.Overviews(); !slices.Equal(got, []Level{M50, M100, M500, KM1}) {
		t.Errorf("25m overviews = %v", got)
	}
	if got := M10.Overviews(); !slices.Equal(got, []Level{M50, M100, M500, KM1}) {
		t.Errorf("10m overviews = %v", got)
	}
}

func TestNativeLevels(t *testing.T) {
	for _, c := range []struct {
		spacing float64
		want    Level
	}{
		{1, M1}, {5, M5}, {10.3, M10}, {23.2, M20}, {30.87, M25}, {92.6, M50}, {231, M200}, {926, M500}, {1000, KM1}, {1852, KM1},
	} {
		if got := NativeFor(c.spacing); got != c.want {
			t.Errorf("NativeFor(%g) = %s, want %s", c.spacing, got, c.want)
		}
	}
}

func TestShapes(t *testing.T) {
	for _, c := range []struct {
		z          Zone
		l          Level
		rows, cols uint64
	}{
		{10, M25, 736_000, 32_000}, {10, KM1, 18_400, 800}, {10, CM10, 184_000_000, 8_000_000}, {UPSNorth, M25, 160_000, 160_000},
	} {
		rows, cols := Layout{c.z, c.l}.Shape()
		if rows != c.rows || cols != c.cols {
			t.Errorf("%s %s: %d x %d", c.z, c.l, rows, cols)
		}
	}
}

func TestChunkEdgesFallOn100KmLines(t *testing.T) {
	for _, l := range Levels() {
		lay := Layout{33, l}
		rows, cols := lay.Shape()
		e := min(l.Cell()*ChunkCells, SquareM)
		for r := uint64(0); r < min(rows/ChunkCells+1, 50); r++ {
			if rows > r*ChunkCells {
				if y := lay.YEdge(r * ChunkCells); math.Mod(y, e) != 0 {
					t.Errorf("%s row chunk %d at %g", l, r, y)
				}
			}
		}
		for c := uint64(0); c*ChunkCells < cols; c++ {
			if x := lay.XEdge(c * ChunkCells); math.Mod(x, e) != 0 {
				t.Errorf("%s col chunk %d at %g", l, c, x)
			}
		}
	}
}

func TestCellsRoundTrip(t *testing.T) {
	l := Layout{10, M25}
	x, y := l.CellCentre(12_345, 678)
	if r, c, ok := l.CellOf(x, y); !ok || r != 12_345 || c != 678 {
		t.Errorf("CellOf = %d, %d, %v", r, c, ok)
	}
	if _, _, ok := l.CellOf(99_999, 0); ok {
		t.Error("cell outside the extent")
	}
	// The equator is a grid line.
	r, _, _ := l.CellOf(500_000, 0.01)
	if l.YEdge(r+1) != 0 {
		t.Errorf("edge below the equator's row is %g", l.YEdge(r+1))
	}
}

func TestPartialLastChunk(t *testing.T) {
	w := Window{10, KM1, 18_000, 0, 1, 1}.Chunk(ChunkCells)
	if w.Rows != 400 || w.Cols != 800 {
		t.Errorf("last chunk %d x %d", w.Rows, w.Cols)
	}
}

func TestSquareNames(t *testing.T) {
	if got := SquareName(10, 491_000, 5_459_000); got != "10:e4n54" {
		t.Error(got)
	}
	if got := SquareName(19, 500_000, -1); got != "19:e5n-1" {
		t.Error(got)
	}
}

// PROJ's answers, recorded by consistency/record.py.
func TestAgainstRecordedPROJ(t *testing.T) {
	raw, err := os.ReadFile("../consistency/testdata/proj_cells.json")
	if err != nil {
		t.Fatal(err)
	}
	var cells []struct {
		Zone, Level string
		Row, Col    uint64
		X, Y        float64
		Lon, Lat    float64
		K, Conv     float64
	}
	if err := json.Unmarshal(raw, &cells); err != nil {
		t.Fatal(err)
	}
	if len(cells) < 500 {
		t.Fatalf("only %d recorded cells", len(cells))
	}
	seen := map[string]bool{}
	worstM, worstK, worstConv := 0.0, 0.0, 0.0
	for _, c := range cells {
		z, err := ParseZone(c.Zone)
		if err != nil {
			t.Fatal(err)
		}
		lv, err := ParseLevel(c.Level)
		if err != nil {
			t.Fatal(err)
		}
		seen[c.Zone] = true
		l := Layout{z, lv}
		x, y := l.CellCentre(c.Row, c.Col)
		if x != c.X || y != c.Y {
			t.Errorf("%s %s cell %d,%d centre %g,%g, recorded %g,%g", c.Zone, c.Level, c.Row, c.Col, x, y, c.X, c.Y)
		}
		lon, lat, err := z.CRS().Inverse(x, y)
		if err != nil {
			t.Fatalf("%s inverse: %v", c.Zone, err)
		}
		dn := (lat - c.Lat) * math.Pi / 180 * 6_371_000
		de := WrapLon(lon-c.Lon) * math.Pi / 180 * ParallelRadius(c.Lat)
		worstM = max(worstM, math.Hypot(dn, de))
		fx, fy, err := z.CRS().Forward(c.Lon, c.Lat)
		if err != nil {
			t.Fatalf("%s forward: %v", c.Zone, err)
		}
		worstM = max(worstM, math.Hypot(fx-x, fy-y))
		k, err := z.ScaleAt(x, y)
		if err != nil {
			t.Fatal(err)
		}
		worstK = max(worstK, math.Abs(k-c.K))
		conv, err := z.Convergence(x, y)
		if err != nil {
			t.Fatal(err)
		}
		worstConv = max(worstConv, math.Abs(conv-c.Conv))
	}
	if len(seen) != 62 {
		t.Errorf("recorded %d zones", len(seen))
	}
	t.Logf("%d cells in %d zones: worst %.3g m, scale %.3g, convergence %.3g°", len(cells), len(seen), worstM, worstK, worstConv)
	if worstM > 1e-3 {
		t.Errorf("worst position difference %g m, want under 1 mm", worstM)
	}
	if worstK > 1e-7 {
		t.Errorf("worst scale difference %g", worstK)
	}
	if worstConv > 1e-4 {
		t.Errorf("worst convergence difference %g°", worstConv)
	}
}

func TestCellArea(t *testing.T) {
	// At the central meridian the scale is 0.9996.
	l := Layout{33, M10}
	r, c, _ := l.CellOf(500_005, 5_000_005)
	a, err := l.CellArea(r, c)
	if err != nil {
		t.Fatal(err)
	}
	if want := 100 / (0.9996 * 0.9996); math.Abs(a-want) > 1e-4 {
		t.Errorf("area %g, want %g", a, want)
	}
}

func TestCover(t *testing.T) {
	ids := func(ws []Window) string {
		s := ""
		for _, w := range ws {
			s += w.Zone.String() + " "
		}
		return s
	}
	for _, c := range []struct {
		name    string
		box     Box
		cover   string
		primary string
	}{
		{"inside a strip", Box{-123.2, 49.2, -123, 49.3}, "10 ", "10 "},
		{"straddling 32|33", Box{11.95, 59.98, 12.05, 60.02}, "32 33 ", "32 33 "},
		{"in the overlap only", Box{12.01, 60, 12.02, 60.01}, "32 33 ", "33 "},
		{"the antimeridian", Box{179.95, 10, -179.95, 10.1}, "01 60 ", "01 60 "},
		{"the equator", Box{14.9, -0.05, 15.1, 0.05}, "33 ", "33 "},
		{"84°N", Box{9, 83.98, 11, 84.02}, "32 upsn ", "32 upsn "},
		{"80°S", Box{9, -80.02, 11, -79.98}, "32 upss ", "32 upss "},
		{"the north pole", Box{-180, 89, 180, 90}, "upsn ", "upsn "},
	} {
		if got := ids(Cover(c.box, M25)); got != c.cover {
			t.Errorf("%s: Cover = %s, want %s", c.name, got, c.cover)
		}
		if got := ids(Primary(c.box, M25)); got != c.primary {
			t.Errorf("%s: Primary = %s, want %s", c.name, got, c.primary)
		}
	}
	if got := len(Cover(Box{-180, -90, 180, 90}, KM1)); got != 62 {
		t.Errorf("the world covers %d zones", got)
	}
}

// Every cell whose centre lies in a box and in what a zone holds must be in that
// zone's window: nothing is lost to the rectangle's edges.
func TestCoverKeepsEveryCell(t *testing.T) {
	boxes := []Box{
		{11.5, 59, 12.5, 61},
		{179, 40, -179, 41},
		{-3, 83, 3, 84.03},
		{0, 88, 90, 90},
		{-120, -90, 120, -89.5},
	}
	for bi, b := range boxes {
		wins := map[Zone]Window{}
		for _, w := range Cover(b, KM1) {
			wins[w.Zone] = w
		}
		east := b.East
		if b.West > b.East {
			east += 360
		}
		const n = 80
		for i := 0; i <= n; i++ {
			for j := 0; j <= n; j++ {
				lon := WrapLon(b.West + (east-b.West)*float64(i)/n)
				lat := b.South + (b.North-b.South)*float64(j)/n
				for _, z := range Zones() {
					if !z.Holds(lon, lat) {
						continue
					}
					x, y, err := z.CRS().Forward(lon, lat)
					if err != nil {
						t.Fatal(err)
					}
					r, c, ok := Layout{z, KM1}.CellOf(x, y)
					if !ok {
						continue
					}
					w, have := wins[z]
					if !have || r < w.Row || r >= w.Row+w.Rows || c < w.Col || c >= w.Col+w.Cols {
						t.Fatalf("box %d: %g, %g is held by %s at cell %d,%d, outside %+v", bi, lon, lat, z, r, c, w)
					}
				}
			}
		}
	}
}

func TestFit(t *testing.T) {
	// Any box up to 10 km on a side fits in one zone: here just under 10 km across
	// the 32|33 edge, measured where the box is widest, along its southern edge.
	dlon := 9999 / ParallelRadius(59.99) * 180 / math.Pi
	for _, off := range []float64{-0.5, -0.25, 0, 0.25, 0.5} {
		west := 12 + (off-0.5)*dlon
		w, ok := Fit(Box{west, 59.99, west + dlon, 60.01}, M25)
		if !ok {
			t.Errorf("a 10 km box at offset %g doesn't fit", off)
			continue
		}
		if w.Zone != 32 && w.Zone != 33 {
			t.Errorf("fit in zone %s", w.Zone)
		}
	}
	if _, ok := Fit(Box{11, 60, 13, 60.1}, M25); ok {
		t.Error("a box 110 km wide across the edge fit")
	}
	if w, ok := Fit(Box{179.99, 0, -179.99, 0.01}, M25); !ok || (w.Zone != 60 && w.Zone != 1) {
		t.Errorf("across the antimeridian: %+v, %v", w, ok)
	}
}

// A point is in the one half-open cell CellOf names, also on a cell edge: a
// central meridian, the equator or a pole (#80).
func TestPointBoxOnCellEdge(t *testing.T) {
	check := func(name string, lon, lat float64, want Window) {
		t.Helper()
		b := Box{lon, lat, lon, lat}
		if w, ok := Fit(b, want.Level); !ok || w != want {
			t.Errorf("%s at %s: Fit = %+v, %v, want %+v", name, want.Level, w, ok, want)
		}
		if ws := Cover(b, want.Level); len(ws) != 1 || ws[0] != want {
			t.Errorf("%s at %s: Cover = %+v, want %+v", name, want.Level, ws, want)
		}
		if ws := Primary(b, want.Level); len(ws) != 1 || ws[0] != want {
			t.Errorf("%s at %s: Primary = %+v, want %+v", name, want.Level, ws, want)
		}
	}
	for _, c := range []struct {
		name     string
		lon, lat float64
		zone     Zone
		row, col uint64
	}{
		{"central meridian of zone 32", 9, 47.1, 32, 167348, 16000},
		{"central meridian of zone 33", 15, 47.1, 33, 167348, 16000},
		{"equator", 14.9, 0, 33, 376000, 15554},
		{"equator on a central meridian", 9, 0, 32, 376000, 16000},
		{"off any edge", 14.9, 47.1, 33, 167348, 15696},
		{"north pole", 0, 90, UPSNorth, 80000, 80000},
		{"south pole", 0, -90, UPSSouth, 80000, 80000},
	} {
		x, y, err := c.zone.CRS().Forward(c.lon, c.lat)
		if err != nil {
			t.Fatal(err)
		}
		if row, col, ok := (Layout{c.zone, M25}).CellOf(x, y); !ok || row != c.row || col != c.col {
			t.Fatalf("%s: CellOf = %d, %d, %v, want %d, %d", c.name, row, col, ok, c.row, c.col)
		}
		check(c.name, c.lon, c.lat, Window{c.zone, M25, c.row, c.col, 1, 1})
	}
	// Easting 500 km, the equator and the poles are cell edges at every level.
	for _, level := range Levels() {
		for _, c := range []struct {
			name     string
			lon, lat float64
			zone     Zone
		}{
			{"equator on a central meridian", 9, 0, 32},
			{"north pole", 0, 90, UPSNorth},
			{"south pole", 0, -90, UPSSouth},
		} {
			x, y, err := c.zone.CRS().Forward(c.lon, c.lat)
			if err != nil {
				t.Fatal(err)
			}
			row, col, ok := Layout{c.zone, level}.CellOf(x, y)
			if !ok {
				t.Fatalf("%s at %s: no cell", c.name, level)
			}
			check(c.name, c.lon, c.lat, Window{c.zone, level, row, col, 1, 1})
		}
	}
}

func TestHeld(t *testing.T) {
	inside := Window{33, M25, 100_000, 15_000, 1000, 1000}
	if all, none := inside.Held(); !all || none {
		t.Errorf("a chunk at the central meridian: all %v none %v", all, none)
	}
	outside := Window{33, M25, 500_000, 0, 1000, 1000}
	if rows, _ := outside.Layout().Shape(); rows == 0 {
		t.Fatal("no rows")
	}
	lon, lat, _ := outside.Grid().CRS.Inverse(100_000, 9_400_000-500_000*25)
	if outside.Zone.Holds(lon, lat) {
		t.Skip("this corner is held")
	}
	if _, none := outside.Held(); !none {
		t.Errorf("a chunk far outside the strip isn't none (%g, %g)", lon, lat)
	}
}

// ClearUnheld must agree with Holds at exact cell centres, apart from cells
// within the mesh's tolerance of the boundary.
func TestClearUnheld(t *testing.T) {
	for _, w := range []Window{
		func() Window { // across zone 33's eastern edge at 60°N, at 25 m
			x, y, _ := Zone(33).CRS().Forward(18.0896, 60)
			r, c, _ := Layout{33, M25}.CellOf(x, y)
			return Window{33, M25, r - 200, c - 200, 400, 400}
		}(),
		func() Window { // across zone 1's western edge, by the antimeridian
			x, y, _ := Zone(1).CRS().Forward(-180.04, 10)
			r, c, _ := Layout{1, M100}.CellOf(x, y)
			return Window{1, M100, r - 100, c - 100, 200, 200}
		}(),
		func() Window { // across the northern cap's limit
			x, y, _ := UPSNorth.CRS().Forward(10, 83.955)
			r, c, _ := Layout{UPSNorth, M100}.CellOf(x, y)
			return Window{UPSNorth, M100, r - 100, c - 100, 200, 200}
		}(),
	} {
		valid := make([]bool, w.Len())
		for i := range valid {
			valid[i] = true
		}
		w.ClearUnheld(valid)
		g := w.Grid()
		cleared := 0
		for r := range g.Rows {
			for c := range g.Cols {
				x, y := g.Centre(r, c)
				lon, lat, err := g.CRS.Inverse(x, y)
				if err != nil {
					t.Fatal(err)
				}
				if !valid[r*g.Cols+c] {
					cleared++
				}
				if valid[r*g.Cols+c] != w.Zone.Holds(lon, lat) && math.Abs(w.Zone.excess(lon, lat)) > 1e-3*w.Level.Cell() {
					t.Errorf("%s cell %d,%d: mask %v, Holds %v, excess %g", w.Zone, r, c, valid[r*g.Cols+c], w.Zone.Holds(lon, lat), w.Zone.excess(lon, lat))
				}
			}
		}
		if cleared == 0 || cleared == w.Len() {
			t.Errorf("%s: cleared %d of %d cells: the window should straddle the edge", w.Zone, cleared, w.Len())
		}
	}
}

func TestMeshError(t *testing.T) {
	// Near the central meridian, at a zone edge, and far north: under 0.1% of a cell.
	for _, lv := range []Level{M1, M25, KM1} {
		for _, p := range [][2]float64{{500_000, 5_450_000}, {160_000, 10}, {110_000, 9_300_000}} {
			l := Layout{10, lv}
			r, c, ok := l.CellOf(p[0], p[1])
			if !ok {
				t.Fatal("outside")
			}
			w := Window{10, lv, r, c, 1, 1}.Chunk(ChunkCells)
			g := w.Grid()
			m := g.LonLat()
			worst := 0.0
			for r := 0; r < g.Rows; r += 7 {
				for c := 0; c < g.Cols; c += 7 {
					x, y := g.Centre(r, c)
					lon, lat, _ := g.CRS.Inverse(x, y)
					mlon, mlat, ok := m.At(r, c)
					if !ok {
						t.Fatal("mesh failed")
					}
					worst = max(worst, math.Hypot((mlat-lat)*111_000, WrapLon(mlon-lon)*math.Pi/180*ParallelRadius(lat)))
				}
			}
			if worst > 1e-3*lv.Cell() {
				t.Errorf("%s at %v: %g m", lv, p, worst)
			}
		}
	}
}

func TestChunksSplitAWindow(t *testing.T) {
	w := Window{10, M25, 1500, 2500, 1000, 1200}
	cells := 0
	var got []string
	for c := range w.Chunks(ChunkCells) {
		cells += c.Len()
		if c.Row/ChunkCells != (c.Row+c.Rows-1)/ChunkCells || c.Col/ChunkCells != (c.Col+c.Cols-1)/ChunkCells {
			t.Errorf("%+v crosses a chunk edge", c)
		}
		got = append(got, fmt.Sprintf("%d,%d", c.Row, c.Col))
	}
	if cells != w.Len() || len(got) != 4 {
		t.Errorf("%d cells in %v", cells, got)
	}
}

func TestBounds(t *testing.T) {
	x, y, _ := Zone(1).CRS().Forward(179.99, 10)
	r, c, _ := Layout{1, M25}.CellOf(x, y)
	b, err := (Window{1, M25, r, c, 40, 40}).Grid().Bounds()
	if err != nil {
		t.Fatal(err)
	}
	if b.West < 179 || b.East > 180 {
		t.Logf("window bounds %+v", b)
	}
}

// WrapLon takes a shorter way for most longitudes, with the same result.
func TestWrapLon(t *testing.T) {
	for _, lon := range []float64{0, math.Copysign(0, -1), 1e-300, -1e-15, 12.34, 179.99999999999997, 180, 180.00000000000003, -180, -180.00000000000003, -179.99999999999997, 359.9, 360, 540, -540, 900.5, -1234.5, 1e9, math.NaN(), math.Inf(1)} {
		want := remEuclid(lon+180, 360) - 180
		if want == -180 {
			want = 180
		}
		if got := WrapLon(lon); got != want && !(math.IsNaN(got) && math.IsNaN(want)) {
			t.Errorf("%v wraps to %v, want %v", lon, got, want)
		}
	}
}
