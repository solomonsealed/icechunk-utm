package consistency

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	geozarr "github.com/solomonsealed/geozarr-go"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

var ctx = context.Background()

func surface(lon, lat float64) float64 {
	sl, cl := math.Sincos(lon * math.Pi / 180)
	sp, cp := math.Sincos(lat * math.Pi / 180)
	return 100*cp*cl + 200*cp*sl + 300*sp
}

type entry struct {
	Zone      string       `json:"zone"`
	Layer     string       `json:"layer"`
	Level     string       `json:"level"`
	Variable  string       `json:"variable"`
	At        *uint64      `json:"at,omitempty"`
	EPSG      int          `json:"epsg"`
	Transform [6]float64   `json:"transform"`
	Bbox      [4]float64   `json:"bbox"`
	Window    space.Window `json:"window"`
	MinCells  int          `json:"min_cells"`
	Tolerance float64      `json:"tolerance"`
}

func newEntry(layer, variable string, w space.Window, at *uint64, tolerance float64) entry {
	l := w.Layout()
	x0, y0, x1, y1 := w.Zone.Extent()
	return entry{
		Zone: w.Zone.String(), Layer: layer, Level: w.Level.String(), Variable: variable, At: at,
		EPSG: w.Zone.EPSG(), Transform: geozarr.Affine(l.Transform()), Window: w,
		Bbox:     [4]float64{float64(x0), float64(y0), float64(x1), float64(y1)},
		MinCells: 1, Tolerance: tolerance,
	}
}

// Go writes a repository through every kind of boundary. The standard Python
// stack reads it, with PROJ deciding where each cell is, then commits on top of
// it, and Go reads that back. Without UTM_PYTHON this test skips.
func TestStandardReaders(t *testing.T) {
	python := os.Getenv("UTM_PYTHON")
	if python == "" {
		t.Skip("set UTM_PYTHON to a Python with consistency/requirements.txt")
	}
	// The versions of what reads, for the record.
	out, err := exec.Command(python, "-I", "check_repo.py", "--versions").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var versions [][2]string
	if err := json.Unmarshal([]byte(lastLine(out)), &versions); err != nil {
		t.Fatalf("check_repo.py --versions: %v\n%s", err, out)
	}
	for _, v := range versions {
		t.Attr(v[0], v[1])
	}

	dir := t.TempDir()
	st := storage.NewLocal(filepath.Join(dir, "repo"))
	db, err := utmdb.Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "surface", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01, Units: "m", Native: space.M25}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "plain", DataType: "float32", Units: "m", Native: space.M100}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "series", DataType: "int16", Fill: int16(-9999), ScaleFactor: 0.1, Native: space.M100, SpatialChunk: 250,
		Dims: []utmdb.Dim{{Name: "time", Size: 3}}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "filled", DataType: "float32", Fill: float32(-9999), Units: "m", Native: space.M100}); err != nil {
		t.Fatal(err)
	}
	const job = "readers-test"
	surfaceAt := func(lon, lat float64) (float64, bool) { return surface(lon, lat), true }
	boxes := map[string]space.Box{
		"32|33 at 60°N":    {West: 11.95, South: 59.98, East: 12.05, North: 60.02},
		"the antimeridian": {West: 179.95, South: 10, East: -179.95, North: 10.05},
		"the equator":      {West: 14.95, South: -0.03, East: 15.05, North: 0.03},
		"south of it":      {West: 18.4, South: -34, East: 18.5, North: -33.95},
		"84°N":             {West: 9.5, South: 83.98, East: 10.5, North: 84.02},
		"80°S":             {West: 9.8, South: -80.02, East: 10.2, North: -79.98},
		"the north pole":   {West: -180, South: 89.9, East: 180, North: 90},
	}
	var patches []utmdb.Patch
	for _, b := range boxes {
		patches = append(patches,
			utmdb.Patch{Layer: "surface", Source: source.Func{Box: b, At: surfaceAt}},
			utmdb.Patch{Layer: "plain", Source: source.Func{Box: b, At: surfaceAt}},
			utmdb.Patch{Layer: "filled", Source: source.Func{Box: b, At: surfaceAt}},
		)
	}
	if _, err := db.Update(ctx, &utmdb.UpdateOptions{Job: job, Concurrency: 4}, patches...); err != nil {
		t.Fatal(err)
	}
	// One time step of the series, with values this type can hold.
	series := space.Box{West: 15, South: 47, East: 15.2, North: 47.1}
	tm := uint64(1)
	if _, err := db.Update(ctx, nil, utmdb.Patch{Layer: "series", At: []uint64{tm}, Source: source.Func{Box: series, At: surfaceAt}}); err != nil {
		t.Fatal(err)
	}
	for _, layer := range []string{"surface", "plain", "series"} {
		if _, err := db.RebuildOverviews(ctx, layer, nil); err != nil {
			t.Fatal(err)
		}
	}

	var windows []entry
	for _, b := range boxes {
		for _, w := range space.Cover(b, space.M25) {
			windows = append(windows, newEntry("surface", "surface", w, nil, 0.0051))
		}
		for _, w := range space.Cover(b, space.M100) {
			windows = append(windows, newEntry("plain", "plain", w, nil, 0.0001))
			windows = append(windows, newEntry("filled", "filled", w, nil, 0.0001))
		}
		// An overview, whose blocks are means of the surface.
		for _, w := range space.Cover(b, space.M500) {
			windows = append(windows, newEntry("surface", "surface", w, nil, 0.02))
		}
	}
	for _, w := range space.Cover(series, space.M100) {
		windows = append(windows, newEntry("series", "series", w, &tm, 0.051))
	}
	t.Attr("windows", strconv.Itoa(len(windows)))

	const row, col = 123_456, 16_000
	raw, err := json.Marshal(map[string]any{
		"windows": windows, "job": job,
		"python_write": map[string]any{"path": "33/surface/25m/surface", "row": row, "col": col, "stored": 4242},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command(python, "-I", "check_repo.py", filepath.Join(dir, "repo"), manifest).CombinedOutput()
	if err != nil {
		t.Fatalf("check_repo.py: %s (%v)\n%s", lastLine(out), err, out)
	}
	var checked struct{ Cells int }
	if err := json.Unmarshal([]byte(lastLine(out)), &checked); err != nil {
		t.Fatalf("check_repo.py: %v\n%s", err, out)
	}
	t.Attr("cells", strconv.Itoa(checked.Cells))

	// Go reads what icechunk-python committed, and writes on top of it.
	again, err := utmdb.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := again.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.ReadWindow(ctx, "surface", space.Window{Zone: 33, Level: space.M25, Row: row, Col: col, Rows: 1, Cols: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := p.Float64s()[0]; math.Abs(v-42.42) > 1e-9 {
		t.Errorf("the cell Python wrote reads %g", v)
	}
	if _, err := again.Update(ctx, nil, utmdb.Patch{Layer: "surface", Source: source.Func{Box: series, At: surfaceAt}}); err != nil {
		t.Errorf("writing on top of Python's commit: %v", err)
	}
}

func lastLine(b []byte) string {
	s := string(b)
	for len(s) > 0 && s[len(s)-1] == '\n' {
		s = s[:len(s)-1]
	}
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '\n' {
			return s[i+1:]
		}
	}
	return s
}
