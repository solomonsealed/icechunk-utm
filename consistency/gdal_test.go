package consistency

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// GDAL reads what Go writes: the proj: and spatial: conventions, multiscales as
// overviews, CF scale and fill, and Blosc chunks, with every value it returns at
// a cell centre matching Go's. GDAL 3.13 reads Zarr but not Icechunk, so the test
// copies the repository's keys into a plain Zarr hierarchy. Where GDAL has its
// Icechunk driver (3.14), it also opens the repository itself. Without UTM_GDAL
// this test skips.
func TestGDAL(t *testing.T) {
	if os.Getenv("UTM_GDAL") == "" {
		t.Skip("set UTM_GDAL=1 with GDAL 3.13 or later on the PATH")
	}
	version := gdalVersions(t)
	if !atLeast(version, 3, 13) {
		t.Fatalf("%s: the conventions and multiscales need GDAL 3.13 or later", version)
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	db, err := utmdb.Create(ctx, storage.NewLocal(repo), nil)
	if err != nil {
		t.Fatal(err)
	}
	zones := []space.Zone{32, 33}
	layers := []utmdb.Layer{
		{Name: "surface", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01, Units: "m", Native: space.M25, Zones: zones},
		{Name: "plain", DataType: "float32", Units: "m", Native: space.M100, Zones: zones},
	}
	box := space.Box{West: 11.95, South: 59.98, East: 12.05, North: 60.02}
	at := func(lon, lat float64) (float64, bool) { return surface(lon, lat), true }
	var patches []utmdb.Patch
	for _, l := range layers {
		if err := db.CreateLayer(ctx, l); err != nil {
			t.Fatal(err)
		}
		patches = append(patches, utmdb.Patch{Layer: l.Name, Source: source.Func{Box: box, At: at}})
	}
	if _, err := db.Update(ctx, nil, patches...); err != nil {
		t.Fatal(err)
	}
	for _, l := range layers {
		if _, err := db.RebuildOverviews(ctx, l.Name, nil); err != nil {
			t.Fatal(err)
		}
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}

	roots := map[string]string{"Zarr": filepath.Join(dir, "plain.zarr")}
	copyStore(t, db, roots["Zarr"])
	if strings.Contains(gdal(t, "gdalinfo", "--formats"), "Icechunk") {
		roots["Icechunk"] = "ICECHUNK:" + repo
	} else {
		t.Log("no Icechunk driver: checking the plain Zarr copy only")
	}

	for driver, root := range roots {
		t.Run(driver, func(t *testing.T) {
			subs := subdatasets(t, root)
			arrays, checked := 0, 0
			for _, l := range layers {
				for _, w := range space.Cover(box, l.Native) {
					arrays++
					checked += checkArray(t, r, subs, l, w)
				}
			}
			t.Attr("arrays", strconv.Itoa(arrays))
			t.Attr("cells", strconv.Itoa(checked))
		})
	}
}

// checkArray checks one zone's array at its native level, with its overviews,
// against what Go wrote, and returns how many cells it compared.
func checkArray(t *testing.T, r *utmdb.Reader, subs []string, l utmdb.Layer, w space.Window) int {
	t.Helper()
	path := fmt.Sprintf("/%s/%s/%s/%s", w.Zone, l.Name, l.Native, l.Name)
	name := ""
	for _, s := range subs {
		if strings.HasSuffix(s, ":"+path) {
			name = s
		}
	}
	if name == "" {
		t.Errorf("%s isn't among GDAL's %d subdatasets, such as %q", path, len(subs), subs[:min(3, len(subs))])
		return 0
	}

	var info struct {
		Size             [2]uint64  `json:"size"`
		GeoTransform     [6]float64 `json:"geoTransform"`
		CoordinateSystem struct {
			WKT string `json:"wkt"`
		} `json:"coordinateSystem"`
		Bands []struct {
			Scale       *float64 `json:"scale"`
			NoDataValue any      `json:"noDataValue"`
			Overviews   []struct {
				Size [2]uint64 `json:"size"`
			} `json:"overviews"`
		} `json:"bands"`
	}
	if err := json.Unmarshal([]byte(gdal(t, "gdalinfo", "-json", name)), &info); err != nil {
		t.Fatalf("%s: %v", path, err)
	}

	// Georeferencing, which a reader that misses the conventions gets wrong
	// without an error.
	native := space.Layout{Zone: w.Zone, Level: l.Native}
	rows, cols := native.Shape()
	if info.Size != [2]uint64{cols, rows} {
		t.Errorf("%s: size %v, want %v", path, info.Size, [2]uint64{cols, rows})
	}
	a := native.Transform()
	if want := [6]float64{a[2], a[0], a[1], a[5], a[3], a[4]}; info.GeoTransform != want {
		t.Errorf("%s: geotransform %v, want %v", path, info.GeoTransform, want)
	}
	if id := fmt.Sprintf(`ID["EPSG",%d]]`, w.Zone.EPSG()); !strings.HasSuffix(strings.TrimSpace(info.CoordinateSystem.WKT), id) {
		t.Errorf("%s: CRS isn't EPSG:%d: %.80q", path, w.Zone.EPSG(), info.CoordinateSystem.WKT)
	}
	if len(info.Bands) != 1 {
		t.Fatalf("%s: %d bands", path, len(info.Bands))
	}
	band := info.Bands[0]
	if l.ScaleFactor != 0 && (band.Scale == nil || *band.Scale != l.ScaleFactor) {
		t.Errorf("%s: scale %v, want %g", path, band.Scale, l.ScaleFactor)
	}
	if fill, ok := l.Fill.(int32); ok && band.NoDataValue != float64(fill) {
		t.Errorf("%s: nodata %v, want %d", path, band.NoDataValue, fill)
	}

	// Multiscales: every level of the chain, in order, as an overview.
	levels := l.Native.Overviews()
	if len(band.Overviews) != len(levels) {
		t.Errorf("%s: %d overviews, want %d, one for each of %v", path, len(band.Overviews), len(levels), levels)
		levels = levels[:min(len(levels), len(band.Overviews))]
	}
	for i, lv := range levels {
		rows, cols := space.Layout{Zone: w.Zone, Level: lv}.Shape()
		if band.Overviews[i].Size != [2]uint64{cols, rows} {
			t.Errorf("%s: overview %d is %v, want %v at %s", path, i+1, band.Overviews[i].Size, [2]uint64{cols, rows}, lv)
		}
	}

	// Values: GDAL finds the centre cell of the window at every level by its
	// coordinates, and has to read what Go reads there.
	checked := 0
	for i, lv := range append([]space.Level{l.Native}, levels...) {
		cw := centre(w, l.Native, lv)
		x, y := space.Layout{Zone: w.Zone, Level: lv}.CellCentre(cw.Row, cw.Col)
		p, err := r.ReadWindow(ctx, l.Name, cw, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := p.Float64s()[0]
		if math.IsNaN(want) {
			t.Errorf("%s at %s: Go has no value at the centre cell", path, lv)
			continue
		}
		args := []string{"-valonly", "-geoloc"}
		if i > 0 {
			args = append(args, "-overview", strconv.Itoa(i))
		}
		args = append(args, name, strconv.FormatFloat(x, 'f', -1, 64), strconv.FormatFloat(y, 'f', -1, 64))
		out := strings.TrimSpace(gdal(t, "gdallocationinfo", args...))
		got, err := strconv.ParseFloat(out, 64)
		if err != nil {
			t.Errorf("%s at %s: GDAL answered %q", path, lv, out)
			continue
		}
		if l.ScaleFactor != 0 {
			got *= l.ScaleFactor // GDAL returns the stored value
		}
		if math.Abs(got-want) > 1e-6*math.Max(1, math.Abs(want)) {
			t.Errorf("%s at %s, (%g, %g): GDAL reads %g, Go %g", path, lv, x, y, got, want)
		}
		checked++
	}
	return checked
}

// centre returns the one-cell window, at level lv, holding the centre of w, a
// window at level native.
func centre(w space.Window, native, lv space.Level) space.Window {
	x, y := space.Layout{Zone: w.Zone, Level: native}.CellCentre(w.Row+w.Rows/2, w.Col+w.Cols/2)
	row, col, _ := space.Layout{Zone: w.Zone, Level: lv}.CellOf(x, y)
	return space.Window{Zone: w.Zone, Level: lv, Row: row, Col: col, Rows: 1, Cols: 1}
}

// copyStore writes every key of main's tip to dir, as a plain Zarr v3 hierarchy.
func copyStore(t *testing.T, db *utmdb.DB, dir string) {
	t.Helper()
	session, err := db.Repository().ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	st := session.Store()
	keys, err := st.ListPrefix(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		b, err := st.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, filepath.FromSlash(k))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// subdatasets returns the names of the arrays GDAL finds under root.
func subdatasets(t *testing.T, root string) []string {
	t.Helper()
	var info struct {
		Metadata map[string]map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(gdal(t, "gdalinfo", "-json", root)), &info); err != nil {
		t.Fatal(err)
	}
	var names []string
	for k, v := range info.Metadata["SUBDATASETS"] {
		if strings.HasSuffix(k, "_NAME") {
			names = append(names, v)
		}
	}
	return names
}

func gdal(t *testing.T, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s%s", name, strings.Join(args, " "), err, out, stderr.String())
	}
	if stderr.Len() > 0 {
		t.Errorf("%s %s: GDAL warned:\n%s", name, strings.Join(args, " "), stderr.String())
	}
	return string(out)
}

// gdalVersions records the versions of GDAL and of the PROJ it runs with, and
// returns GDAL's.
func gdalVersions(t *testing.T) string {
	t.Helper()
	version := strings.TrimSpace(gdal(t, "gdalinfo", "--version"))
	t.Attr("gdal", version)
	for line := range strings.Lines(gdal(t, "gdalinfo", "--build")) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "PROJ_RUNTIME_VERSION="); ok {
			t.Attr("proj", v)
		}
	}
	return version
}

// atLeast reports whether "GDAL 3.13.4, released ..." is at least major.minor.
func atLeast(version string, major, minor int) bool {
	var ma, mi int
	if _, err := fmt.Sscanf(version, "GDAL %d.%d", &ma, &mi); err != nil {
		return false
	}
	return ma > major || ma == major && mi >= minor
}
