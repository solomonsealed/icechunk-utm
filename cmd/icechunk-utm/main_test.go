package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/geozarr-go/icechunksrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/export"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

var ctx = context.Background()

// cli runs a command line and returns what it printed.
func cli(t *testing.T, args ...string) string {
	t.Helper()
	var out, errs bytes.Buffer
	if err := run(ctx, args, &out, &errs); err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, errs.String())
	}
	return out.String()
}

func cliErr(args ...string) error {
	return run(ctx, args, io.Discard, io.Discard)
}

// surface is the source's values: linear, so bilinear sampling is exact.
func surface(lon, lat float64) float64 { return 100 + 50*(lon+120) + 20*(lat-49) }

// writeSource writes a lon/lat raster of surface over a box across the edge
// between zones 10 and 11, at 49°N, as xarray and rioxarray write one.
func writeSource(t *testing.T, write func(*geozarr.DatasetSpec) error) {
	t.Helper()
	const d = 0.002
	const rows, cols = 50, 200
	lons, lats := make([]float64, cols), make([]float64, rows)
	vals := make([]float32, rows*cols)
	for c := range lons {
		lons[c] = -120.2 + (float64(c)+0.5)*d
	}
	for r := range lats {
		lats[r] = 49.3 - (float64(r)+0.5)*d
		for c := range lons {
			vals[r*cols+c] = float32(surface(lons[c], lats[r]))
		}
	}
	xs, _ := zarr.FromSlice([]uint64{cols}, lons)
	ys, _ := zarr.FromSlice([]uint64{rows}, lats)
	vs, _ := zarr.FromSlice([]uint64{rows, cols}, vals)
	spec := &geozarr.DatasetSpec{Variables: []*geozarr.VariableSpec{
		{Name: "x", Dims: []string{"x"}, Data: &geozarr.Data{Values: xs}},
		{Name: "y", Dims: []string{"y"}, Data: &geozarr.Data{Values: ys}},
		{Name: "dem", Dims: []string{"y", "x"}, Data: &geozarr.Data{Values: vs}},
	}}
	if err := spec.WriteCRS(space.LonLatCRS(), nil); err != nil {
		t.Fatal(err)
	}
	if err := write(spec); err != nil {
		t.Fatal(err)
	}
}

// update takes the sources that Update takes and no others, and gives the same
// cells. The files don't say which datum the heights are in, so a flag does.
func TestUpdateFrames(t *testing.T) {
	dir := t.TempDir()
	world, patch := filepath.Join(dir, "world"), filepath.Join(dir, "patch.zarr")
	writeSource(t, func(spec *geozarr.DatasetSpec) error {
		return geozarr.Write(ctx, zarr.NewLocalStore(patch), "", spec, nil)
	})
	cli(t, "init", world)
	db, err := utmdb.Open(ctx, storage.NewLocal(world), nil)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := geozarr.Open(ctx, geozarr.StoreSource(zarr.NewLocalStoreReadOnly(patch)), "")
	if err != nil {
		t.Fatal(err)
	}
	const grs80 = `SPHEROID["GRS 1980",6378137,298.257222101]],PRIMEM["Greenwich",0],UNIT["degree",0.0174532925199433]]`
	const nad83_2011 = `GEOGCS["NAD83(2011)",DATUM["NAD83_National_Spatial_Reference_System_2011",` + grs80
	const assume = "the positions are already in WGS 84"
	cells := map[string][]float64{} // of each accepted case
	for i, c := range []struct {
		name, crs, vertical, assume string
		accepted                    bool
	}{
		{"WGS 84", "EPSG:4326", "EGM2008", "", true},
		{"NAD83(2011)", nad83_2011, "EGM2008", "", true},
		{"ITRF2014", `GEOGCS["ITRF2014",DATUM["International_Terrestrial_Reference_Frame_2014",` + grs80, "EGM2008", "", true},
		{"NAD83(2011), as it is", nad83_2011, "EGM2008", assume, true},
		{"NAD83(2011), heights in NAVD88", nad83_2011, "NAVD88", "", false},
		{"NAD83(2011), heights in no datum", nad83_2011, "", "", false},
		{"WGS 84, heights in NAVD88", "EPSG:4326", "NAVD88", "", false},
		{"NAD83 of 1986", "EPSG:4269", "EGM2008", "", false},
		{"an ellipsoid without a datum", "+proj=longlat +ellps=GRS80", "EGM2008", "", false},
	} {
		// Each side has a layer of its own.
		layers := [2]string{fmt.Sprintf("library%d", i), fmt.Sprintf("command%d", i)}
		for _, l := range layers {
			if err := db.CreateLayer(ctx, utmdb.Layer{Name: l, DataType: "float64", Native: space.M50, SpatialChunk: 250, VerticalDatum: "EGM2008", Zones: []space.Zone{10, 11}}); err != nil {
				t.Fatal(err)
			}
		}
		crs, err := geozarr.ParseCRS(c.crs)
		if err != nil {
			t.Fatal(err)
		}
		r, err := source.NewRaster(ctx, ds, "dem", &source.RasterOptions{CRS: crs, Frame: &space.Frame{Vertical: c.vertical}})
		if err != nil {
			t.Fatal(err)
		}
		_, want := db.Update(ctx, nil, utmdb.Patch{Layer: layers[0], Source: r, AssumeFrame: c.assume})
		got := cliErr("update", world, layers[1], "-src", patch, "-var", "dem", "-crs", c.crs, "-vertical", c.vertical, "-assume-frame", c.assume)
		if (want == nil) != c.accepted || (got == nil) != c.accepted {
			t.Errorf("%s: %v from Update, %v from update", c.name, want, got)
			continue
		}
		if !c.accepted {
			if !errors.Is(got, utmdb.ErrFrame) || !strings.Contains(got.Error(), "-assume-frame") {
				t.Errorf("%s: %v", c.name, got)
			}
			continue
		}
		rd, err := db.Reader(ctx, icechunk.AtBranch("main"))
		if err != nil {
			t.Fatal(err)
		}
		var vals [2][]float64
		for k, l := range layers {
			ps, err := rd.Read(ctx, l, space.Box{West: -120.05, South: 49.23, East: -120.03, North: 49.27}, 0, nil)
			if err != nil || len(ps) != 1 {
				t.Fatal(len(ps), err)
			}
			vals[k] = ps[0].Float64s()
		}
		if !slices.Equal(vals[0], vals[1]) {
			t.Errorf("%s: Update and update give different cells", c.name)
		}
		cells[c.name] = vals[1]
	}
	// The surface rises by 50 a degree to the east and by 20 to the north, so the
	// values show where a source was put. PROJ moves NAD83(2011) by 1.5 m, which
	// is 9.39e-4 here, and ITRF2014 by less than a millimetre.
	for name, want := range map[string]float64{"NAD83(2011)": 9.39e-4, "ITRF2014": 0, "NAD83(2011), as it is": 0} {
		for i, v := range cells[name] {
			if d := v - cells["WGS 84"][i]; math.Abs(d-want) > 2e-5 {
				t.Fatalf("%s: cell %d differs by %g from the unshifted one, want %g", name, i, d, want)
			}
		}
	}
}

var snapshotLine = regexp.MustCompile(`^[0-9A-Z]{20}$`)

// The commands, end to end, on a grid on local disk with a Zarr source.
func TestCommands(t *testing.T) {
	dir := t.TempDir()
	world := filepath.Join(dir, "world")
	patch := filepath.Join(dir, "patch.zarr")
	writeSource(t, func(ds *geozarr.DatasetSpec) error {
		return geozarr.Write(ctx, zarr.NewLocalStore(patch), "", ds, nil)
	})

	cli(t, "init", world)
	if err := cliErr("init", world); err == nil {
		t.Error("init made a second grid in one place")
	}
	if err := cliErr("layer", "add", world, "elevation", "-dtype", "int32", "-native", "25m"); !errors.Is(err, utmdb.ErrInvalidLayer) {
		t.Errorf("an integer layer with no fill: %v", err)
	}
	cli(t, "layer", "add", world, "elevation", "-dtype", "int32", "-fill", "-2147483648", "-scale", "0.01",
		"-units", "m", "-native", "25m", "-aggregate", "mean", "-vertical", "EGM2008", "-zones", "10,11")

	// The source's files don't name a vertical datum.
	update := []string{"update", world, "elevation", "-src", patch, "-var", "dem", "-job", "j1"}
	if err := cliErr(update...); !errors.Is(err, utmdb.ErrFrame) {
		t.Fatalf("a source with no vertical datum: %v", err)
	}
	update = append(update, "-vertical", "EGM2008")
	out := cli(t, update...)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !snapshotLine.MatchString(lines[0]) ||
		!strings.HasPrefix(lines[1], "zone 10: ") || !strings.HasPrefix(lines[2], "zone 11: ") {
		t.Fatalf("update printed\n%s", out)
	}
	updated := lines[0]
	if got := cli(t, update...); got != updated+" already applied\n" {
		t.Errorf("the job again printed %q", got)
	}

	// A box too wide for one zone comes back as a piece from each.
	box := "-120.1,49.22,-119.9,49.28"
	piece := filepath.Join(dir, "piece.zarr")
	out = cli(t, "read", world, "elevation", "-bbox", box, "-level", "25m", "-o", piece)
	if !strings.HasPrefix(out, piece+"/10  EPSG:32610  ") || !strings.Contains(out, "\n"+piece+"/11  EPSG:32611  ") {
		t.Errorf("read printed\n%s", out)
	}
	checkPieces(t, world, piece, space.Box{West: -120.1, South: 49.22, East: -119.9, North: 49.28}, space.M25, surface)
	if err := cliErr("read", world, "elevation", "-bbox", box, "-o", piece); err == nil {
		t.Error("read wrote over an earlier read")
	}

	out = cli(t, "overviews", world, "elevation", "-concurrency", "4")
	if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) != 3 || !snapshotLine.MatchString(lines[0]) {
		t.Fatalf("overviews printed\n%s", out)
	}
	if out := cli(t, "overviews", world, "elevation"); out != "" {
		t.Errorf("overviews with nothing to do printed %q", out)
	}
	if out := cli(t, "overviews", world, "elevation", "-since", updated); out != "" {
		t.Errorf("overviews since the update printed %q", out)
	}
	if err := cliErr("overviews", world, "elevation", "-since", "nowhere"); err == nil {
		t.Error("overviews since a ref that isn't there")
	}
	coarse := filepath.Join(dir, "coarse.zarr")
	cli(t, "read", world, "elevation", "-bbox", box, "-level", "50m", "-o", coarse)
	checkPieces(t, world, coarse, space.Box{West: -120.1, South: 49.22, East: -119.9, North: 49.28}, space.M50, nil)

	// A box zone 11 holds, grown to whole kilometres, as a COG with its overview.
	tif := filepath.Join(dir, "window.tif")
	exportBox := []string{"export", world, "elevation", "-bbox", "-120.05,49.2,-119.85,49.3", "-level", "25m", "-o", tif}
	w, _ := space.Fit(space.Box{West: -120.05, South: 49.2, East: -119.85, North: 49.3}, space.M25)
	w = export.Align(w, space.KM1)
	if out, want := cli(t, exportBox...), fmt.Sprintf("%s  EPSG:32611  %d x %d  25m 50m\n", tif, w.Rows, w.Cols); out != want {
		t.Errorf("export printed %q, want %q", out, want)
	}
	report, err := cog.Validate(ctx, zarr.NewLocalStoreReadOnly(dir), "window.tif", &cog.ValidateOptions{Full: true})
	if err != nil || !report.Valid() {
		t.Errorf("the export isn't a valid COG: %v %+v", err, report)
	}
	f, err := geotiff.Open(ctx, zarr.NewLocalStoreReadOnly(dir), "window.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	if img := f.Main(); img.Width() != int(w.Cols) || img.Height() != int(w.Rows) || len(f.Overviews(img)) != 1 {
		t.Errorf("the export is %d x %d with %d overviews, want %d x %d with 1", img.Width(), img.Height(), len(f.Overviews(img)), w.Cols, w.Rows)
	}
	if err := cliErr(exportBox...); err == nil {
		t.Error("export wrote over an earlier export")
	}
	if err := cliErr("export", world, "elevation", "-bbox", box, "-level", "25m", "-o", filepath.Join(dir, "wide.tif")); err == nil {
		t.Error("export of a box no one zone holds")
	}

	out = cli(t, "log", world)
	for _, want := range []string{
		`"utm:job":"j1"`, `"utm:source":"zarr:` + patch + `:dem"`, `"utm:service":"` + service + `"`,
		`"utm:overviews_of":"elevation"`, "  create layer elevation\n", "  create grid\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log has no %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "__icechunk") {
		t.Errorf("log shows Icechunk's bookkeeping:\n%s", out)
	}
	if out := cli(t, "log", world, "-n", "1"); !strings.Contains(out, "overviews of elevation") || strings.Count(out, "\n") != 2 {
		t.Errorf("log -n 1 printed\n%s", out)
	}
}

// checkPieces checks that each piece read writes is the library's read of the
// same box, that it opens as a source in its zone's CRS and on its lattice,
// and that its values are want's, where want is given.
func checkPieces(t *testing.T, world, out string, box space.Box, lv space.Level, want func(lon, lat float64) float64) {
	t.Helper()
	db, err := utmdb.Open(ctx, storage.NewLocal(world), nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}
	pieces, err := r.Read(ctx, "elevation", box, lv, nil)
	if err != nil {
		t.Fatal(err)
	}
	src := geozarr.StoreSource(zarr.NewLocalStoreReadOnly(out))
	for _, p := range pieces {
		ds, err := geozarr.Open(ctx, src, p.Window.Zone.String())
		if err != nil {
			t.Fatal(err)
		}
		// As a source, the way update would read it back.
		s, err := source.NewRaster(ctx, ds, "elevation", nil)
		if err != nil {
			t.Fatal(err)
		}
		g, wg := s.Grid(), p.Window.Grid()
		if g.Transform != wg.Transform || g.Rows != wg.Rows || g.Cols != wg.Cols {
			t.Errorf("zone %s: transform %v, %d x %d, want %v, %d x %d", p.Window.Zone, g.Transform, g.Rows, g.Cols, wg.Transform, wg.Rows, wg.Cols)
		}
		x0, y0, _ := wg.CRS.Forward(-120, 49.25)
		x1, y1, err := g.CRS.Forward(-120, 49.25)
		if err != nil || math.Abs(x1-x0) > 1e-6 || math.Abs(y1-y0) > 1e-6 {
			t.Errorf("zone %s: CRS %s puts a point at %g, %g, want %g, %g", p.Window.Zone, g.CRS, x1, y1, x0, y0)
		}
		data, err := ds.Variable("elevation").Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got, err := data.Float64s()
		if err != nil {
			t.Fatal(err)
		}
		lib := p.Float64s()
		valid := 0
		for i := range lib {
			if got[i] != lib[i] && !(math.IsNaN(got[i]) && math.IsNaN(lib[i])) {
				t.Fatalf("zone %s cell %d: %g, the library reads %g", p.Window.Zone, i, got[i], lib[i])
			}
			if math.IsNaN(lib[i]) {
				continue
			}
			valid++
			if want != nil {
				pg := p.Window.Grid()
				x, y := pg.Centre(i/pg.Cols, i%pg.Cols)
				lon, lat, _ := pg.CRS.Inverse(x, y)
				if math.Abs(lib[i]-want(lon, lat)) > 0.006 {
					t.Fatalf("zone %s at %g, %g: %g, want %g", p.Window.Zone, lon, lat, lib[i], want(lon, lat))
				}
			}
		}
		if valid == 0 {
			t.Errorf("zone %s has no values", p.Window.Zone)
		}
	}
}

// A source in an Icechunk repository, at a tag, and a read in a polar zone.
func TestIcechunkSource(t *testing.T) {
	dir := t.TempDir()
	world := filepath.Join(dir, "world")
	srcDir := filepath.Join(dir, "source")
	repo, err := icechunk.Create(ctx, storage.NewLocal(srcDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := repo.WritableSession(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	writeSource(t, func(ds *geozarr.DatasetSpec) error { return icechunksrc.Write(ctx, w, "dem", ds, nil) })
	id, err := w.Commit(ctx, "source", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateTag(ctx, "v1", id); err != nil {
		t.Fatal(err)
	}

	cli(t, "init", world)
	cli(t, "layer", "add", world, "elevation", "-dtype", "float32", "-native", "100m", "-zones", "10,11,upsn")
	out := cli(t, "update", world, "elevation", "-src", "file://"+srcDir, "-group", "dem", "-var", "dem", "-src-ref", "v1")
	if !snapshotLine.MatchString(strings.SplitN(out, "\n", 2)[0]) {
		t.Fatalf("update printed\n%s", out)
	}
	if out := cli(t, "log", world, "-n", "1"); !strings.Contains(out, `"utm:source":"icechunk:file://`+srcDir+"@"+id.String()+`:dem"`) {
		t.Errorf("log printed\n%s", out)
	}
	checkPieces(t, world, func() string {
		out := filepath.Join(dir, "piece.zarr")
		cli(t, "read", world, "elevation", "-bbox", "-120.1,49.22,-119.9,49.28", "-o", out)
		return out
	}(), space.Box{West: -120.1, South: 49.22, East: -119.9, North: 49.28}, space.M100, surface)

	// The library writes near the pole, and read writes it in EPSG:5041.
	db, err := utmdb.Open(ctx, storage.NewLocal(world), nil)
	if err != nil {
		t.Fatal(err)
	}
	polar := space.Box{West: 10, South: 85, East: 10.2, North: 85.02}
	at := func(lon, lat float64) (float64, bool) { return 7, true }
	if _, err := db.Update(ctx, nil, utmdb.Patch{Layer: "elevation", Source: source.Func{Box: polar, At: at}}); err != nil {
		t.Fatal(err)
	}
	piece := filepath.Join(dir, "cap.zarr")
	if out := cli(t, "read", world, "elevation", "-bbox", "10,85,10.2,85.02", "-o", piece); !strings.HasPrefix(out, piece+"/upsn  EPSG:5041  ") {
		t.Errorf("read printed %q", out)
	}
	checkPieces(t, world, piece, polar, space.M100, nil)

	// A Grid62 repository is refused as a source too.
	if w, err = repo.WritableSession(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if err := w.SetMetadata(ctx, "/", []byte(`{"zarr_format":3,"node_type":"group","attributes":{"grid62:version":1}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(ctx, "grid62", nil); err != nil {
		t.Fatal(err)
	}
	args := []string{"update", world, "elevation", "-src", "file://" + srcDir, "-group", "dem", "-var", "dem"}
	if err := run(ctx, args, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "Grid62") {
		t.Errorf("a Grid62 source: %v", err)
	}
}

func TestLocate(t *testing.T) {
	out := cli(t, "locate", "-123.12", "49.28")
	z := space.Zone(10)
	x, y, _ := z.CRS().Forward(-123.12, 49.28)
	if want := fmt.Sprintf("zone 10  EPSG:32610  x %.2f  y %.2f  square %s\n", x, y, space.SquareName(z, x, y)); !strings.HasPrefix(out, want) {
		t.Errorf("got\n%s\nwant it to start\n%s", out, want)
	}
	r, c, _ := space.Layout{Zone: z, Level: space.M25}.CellOf(x, y)
	if want := regexp.MustCompile(fmt.Sprintf(`\n25m +%d +%d +%d,%d\n`, r, c, r/1000, c/1000)); !want.MatchString(out) {
		t.Errorf("no 25 m cell %d, %d in\n%s", r, c, out)
	}
	if n := strings.Count(out, "zone "); n != 1 {
		t.Errorf("%d zones far from any edge", n)
	}
	// 1.5 km west of the edge between zones 10 and 11, inside 11's overlap.
	out = cli(t, "locate", "-120.02", "49.28")
	if !strings.HasPrefix(out, "zone 10 ") || !strings.Contains(out, "\n\nzone 11 ") {
		t.Errorf("by the edge:\n%s", out)
	}
	for _, args := range [][]string{{"locate", "10", "95"}, {"locate", "x", "1"}} {
		if err := cliErr(args...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

func TestParse(t *testing.T) {
	newFS := func() (*flag.FlagSet, *string, *string) {
		fs := newFlags("test", "<a> <b>", io.Discard)
		return fs, fs.String("fill", "", ""), fs.String("bbox", "", "")
	}
	for _, c := range []struct {
		args       []string
		pos        []string
		fill, bbox string
	}{
		{[]string{"a", "b", "-fill", "-9999"}, []string{"a", "b"}, "-9999", ""},
		{[]string{"-fill=1", "a", "-bbox", "-1,2,3,4", "b"}, []string{"a", "b"}, "1", "-1,2,3,4"},
		{[]string{"-123.12", "49.28"}, []string{"-123.12", "49.28"}, "", ""},
		{[]string{"--fill", "2", "--", "-a", "b"}, []string{"-a", "b"}, "2", ""},
	} {
		fs, fill, bbox := newFS()
		pos, err := parse(fs, c.args, 2)
		if err != nil || strings.Join(pos, " ") != strings.Join(c.pos, " ") || *fill != c.fill || *bbox != c.bbox {
			t.Errorf("%q: %q, fill %q, bbox %q, %v", c.args, pos, *fill, *bbox, err)
		}
	}
	for _, args := range [][]string{{"a"}, {"a", "b", "c"}, {"a", "b", "-nope", "1"}, {"a", "b", "-fill"}} {
		fs, _, _ := newFS()
		var ue usageError
		if _, err := parse(fs, args, 2); !errors.As(err, &ue) {
			t.Errorf("%q: %v, want a usage error", args, err)
		}
	}
	fs, _, _ := newFS()
	if _, err := parse(fs, []string{"-h"}, 2); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: %v", err)
	}
	var ue usageError
	if err := cliErr("nope"); !errors.As(err, &ue) {
		t.Errorf("an unknown command: %v", err)
	}
}

func TestFillValue(t *testing.T) {
	for _, c := range []struct {
		dtype, s string
		want     any
	}{
		{"int8", "-128", int8(-128)},
		{"int32", "-2147483648", int32(math.MinInt32)},
		{"int64", "-9223372036854775808", int64(math.MinInt64)},
		{"uint16", "65535", uint16(65535)},
		{"uint64", "18446744073709551615", uint64(math.MaxUint64)},
		{"float32", "-9999", float32(-9999)},
		{"float64", "-1e30", -1e30},
	} {
		if got, err := fillValue(c.dtype, c.s); err != nil || got != c.want {
			t.Errorf("%s %s: %v (%T), %v", c.dtype, c.s, got, got, err)
		}
	}
	if got, err := fillValue("float32", "nan"); err != nil || !math.IsNaN(float64(got.(float32))) {
		t.Errorf("float32 nan: %v, %v", got, err)
	}
	for _, c := range [][2]string{{"int8", "128"}, {"uint8", "-1"}, {"int32", "1.5"}, {"float32", "x"}, {"complex64", "1"}} {
		if got, err := fillValue(c[0], c[1]); err == nil {
			t.Errorf("%s %s: %v", c[0], c[1], got)
		}
	}
	if got, err := fillValue("int32", ""); got != nil || err != nil {
		t.Errorf("no fill: %v, %v", got, err)
	}
}

func TestLocations(t *testing.T) {
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_ENDPOINT_URL", "R2_ACCOUNT_ID"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	for _, loc := range []string{dir, "file://" + dir} {
		if st, err := openStorage(loc); err != nil {
			t.Errorf("%s: %v", loc, err)
		} else if _, ok := st.(*storage.Local); !ok {
			t.Errorf("%s: %T", loc, st)
		}
		if st, err := openStore(loc); err != nil {
			t.Errorf("%s: %v", loc, err)
		} else if _, ok := st.(*zarr.LocalStore); !ok {
			t.Errorf("%s: %T", loc, st)
		}
	}
	for _, loc := range []string{"s3://bucket/world", "gs://bucket/world", "https://example.com/world"} {
		if _, err := openStorage(loc); err != nil {
			t.Errorf("%s: %v", loc, err)
		}
		if _, err := openStore(loc); err != nil {
			t.Errorf("%s: %v", loc, err)
		}
	}
	for _, loc := range []string{"r2://bucket/world", "s3://", "ftp://host/world"} {
		if _, err := openStorage(loc); err == nil {
			t.Errorf("%s: no error", loc)
		}
		if _, err := openStore(loc); err == nil {
			t.Errorf("%s: no error", loc)
		}
	}
}

// stoppedOnce ends as soon as a file is there, as if the command was stopped then.
type stoppedOnce struct {
	context.Context
	file string
}

func (c stoppedOnce) Err() error {
	if _, err := os.Stat(c.file); err == nil {
		return context.Canceled
	}
	return nil
}

// files returns the content of each file below a directory.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		out[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A read that is stopped in its second zone leaves the store as it was, and the
// same command then succeeds. One that finds a zone there writes nothing.
func TestReadIsWholeOrNothing(t *testing.T) {
	dir := t.TempDir()
	world, out := filepath.Join(dir, "world"), filepath.Join(dir, "out.zarr")
	cli(t, "init", world)
	cli(t, "layer", "add", world, "elevation", "-dtype", "float32", "-native", "1km")
	across := func(lon string) []string { return []string{"read", world, "elevation", "-bbox", lon, "-o", out} }
	read := func(ctx context.Context, args []string) error { return run(ctx, args, io.Discard, io.Discard) }

	first := stoppedOnce{ctx, filepath.Join(out, "33", "x", "zarr.json")}
	if err := read(first, across("11.9,47,12.1,47.1")); !errors.Is(err, context.Canceled) {
		t.Fatalf("a read that was stopped: %v", err)
	}
	if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("it left the store: %v", err)
	}
	cli(t, across("11.9,47,12.1,47.1")...) // zones 32 and 33
	before := files(t, out)

	second := stoppedOnce{ctx, filepath.Join(out, "35", "x", "zarr.json")}
	if err := read(second, across("23.9,47,24.1,47.1")); !errors.Is(err, context.Canceled) { // 34 and 35
		t.Fatalf("a read that was stopped: %v", err)
	}
	if err := read(ctx, across("17.9,47,18.1,47.1")); !errors.Is(err, zarr.ErrExists) { // 33 and 34
		t.Errorf("a read of a zone that is there: %v", err)
	}
	if after := files(t, out); !maps.Equal(before, after) {
		t.Errorf("the store has %d files, and had %d others", len(after), len(before))
	}
	cli(t, across("23.9,47,24.1,47.1")...)
	g, err := zarr.OpenGroup(ctx, zarr.NewLocalStore(out), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	members, err := g.Members(ctx)
	if err != nil || len(members) != 4 {
		t.Errorf("the store lists %d zones, %v", len(members), err)
	}
}
