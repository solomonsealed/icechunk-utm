package consistency

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/solomonsealed/geotiff-go/cog"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/export"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// GDAL reads the COGs export writes: GDAL's validate_cloud_optimized_geotiff.py
// passes them with --full-check, gdalinfo finds the zone's CRS (327zz south of
// the equator), the window's transform, nodata, scale and every overview, and
// gdal_translate reads at every level the bytes Go's Read returns, which
// gdallocationinfo finds at the coordinates of the window's centre cell. Without
// UTM_GDAL this test skips.
func TestGDALExport(t *testing.T) {
	if os.Getenv("UTM_GDAL") == "" {
		t.Skip("set UTM_GDAL=1 with GDAL 3.13 or later on the PATH")
	}
	t.Log(strings.TrimSpace(gdal(t, "gdalinfo", "--version")))

	db, err := utmdb.Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	l := utmdb.Layer{Name: "surface", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01, Units: "m",
		Native: space.M25, Zones: []space.Zone{33}}
	if err := db.CreateLayer(ctx, l); err != nil {
		t.Fatal(err)
	}
	boxes := map[string]space.Box{
		"north": {West: 14.8, South: 59.9, East: 15.2, North: 60.1},
		"south": {West: 14.85, South: -30.1, East: 15.15, North: -29.9},
	}
	at := func(lon, lat float64) (float64, bool) { return surface(lon, lat), true }
	var patches []utmdb.Patch
	for _, b := range boxes {
		patches = append(patches, utmdb.Patch{Layer: l.Name, Source: source.Func{Box: b, At: at}})
	}
	if _, err := db.Update(ctx, &utmdb.UpdateOptions{Concurrency: 4}, patches...); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RebuildOverviews(ctx, l.Name, nil); err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	for name, b := range boxes {
		t.Run(name, func(t *testing.T) {
			w, ok := space.Fit(b, l.Native)
			if !ok {
				t.Fatalf("%v doesn't fit one zone", b)
			}
			w = export.Align(w, space.KM1)
			src, err := export.New(ctx, r, l.Name, w, &export.Options{
				Levels: []space.Level{space.M50, space.M100, space.M500, space.KM1},
			})
			if err != nil {
				t.Fatal(err)
			}
			spec := src.Spec()
			spec.Compress = cog.Deflate
			spec.Predictor = cog.Horizontal
			path := filepath.Join(dir, name+".tif")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := cog.Write(ctx, cog.NewFileOutput(f), spec, src); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			checkExport(t, r, src, l, path, dir)
		})
	}
}

// checkExport checks one exported file against what Go reads.
func checkExport(t *testing.T, r *utmdb.Reader, src *export.Source, l utmdb.Layer, path, dir string) {
	t.Helper()
	out := gdal(t, "python3", "-m", "osgeo_utils.samples.validate_cloud_optimized_geotiff", "--full-check=yes", path)
	if !strings.Contains(out, "is a valid cloud optimized GeoTIFF") {
		t.Errorf("GDAL's validator: %s", out)
	}

	w := src.Window(0)
	epsg := w.Zone.EPSG()
	offset := 0.0
	if w.Layout().YEdge(w.Row) <= 0 {
		epsg, offset = epsg+100, 10_000_000
	}
	var info struct {
		Size             [2]int     `json:"size"`
		GeoTransform     [6]float64 `json:"geoTransform"`
		CoordinateSystem struct {
			WKT string `json:"wkt"`
		} `json:"coordinateSystem"`
		Bands []struct {
			Type        string   `json:"type"`
			Scale       *float64 `json:"scale"`
			Unit        string   `json:"unit"`
			NoDataValue any      `json:"noDataValue"`
			Overviews   []struct {
				Size [2]int `json:"size"`
			} `json:"overviews"`
		} `json:"bands"`
	}
	if err := json.Unmarshal([]byte(gdal(t, "gdalinfo", "-json", path)), &info); err != nil {
		t.Fatal(err)
	}
	if info.Size != [2]int{int(w.Cols), int(w.Rows)} {
		t.Errorf("size %v, want %d × %d", info.Size, w.Cols, w.Rows)
	}
	layout := w.Layout()
	cell := w.Level.Cell()
	if want := [6]float64{layout.XEdge(w.Col), cell, 0, layout.YEdge(w.Row) + offset, 0, -cell}; info.GeoTransform != want {
		t.Errorf("geotransform %v, want %v", info.GeoTransform, want)
	}
	if id := fmt.Sprintf(`ID["EPSG",%d]]`, epsg); !strings.HasSuffix(strings.TrimSpace(info.CoordinateSystem.WKT), id) {
		t.Errorf("CRS isn't EPSG:%d: %.80q", epsg, info.CoordinateSystem.WKT)
	}
	if len(info.Bands) != 1 {
		t.Fatalf("%d bands", len(info.Bands))
	}
	band := info.Bands[0]
	if band.Type != "Int32" || band.Scale == nil || *band.Scale != l.ScaleFactor || band.Unit != l.Units || band.NoDataValue != float64(math.MinInt32) {
		t.Errorf("band of %s, scale %v, unit %q, nodata %v", band.Type, band.Scale, band.Unit, band.NoDataValue)
	}
	levels := src.Levels()
	if len(band.Overviews) != len(levels) {
		t.Fatalf("%d overviews, want %d", len(band.Overviews), len(levels))
	}

	for i := range 1 + len(levels) {
		lw := src.Window(i)
		if i > 0 && band.Overviews[i-1].Size != [2]int{int(lw.Cols), int(lw.Rows)} {
			t.Errorf("overview %d is %v, want %d × %d", i, band.Overviews[i-1].Size, lw.Cols, lw.Rows)
		}
		p, err := r.ReadWindow(ctx, l.Name, lw, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Every value, as GDAL reads it.
		raw := filepath.Join(dir, fmt.Sprintf("level%d.bin", i))
		args := []string{"-q", "-of", "ENVI"}
		if i > 0 {
			args = append(args, "-ovr", strconv.Itoa(i-1))
		}
		gdal(t, "gdal_translate", append(args, path, raw)...)
		got, err := os.ReadFile(raw)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, p.Values.Data) {
			t.Errorf("level %d (%s): GDAL reads other values than Go", i, lw.Level)
		}

		// Where the level is: the centre cell, found by its coordinates.
		c := space.Window{Zone: lw.Zone, Level: lw.Level, Row: lw.Row + lw.Rows/2, Col: lw.Col + lw.Cols/2, Rows: 1, Cols: 1}
		x, y := lw.Layout().CellCentre(c.Row, c.Col)
		cp, err := r.ReadWindow(ctx, l.Name, c, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := cp.Float64s()[0]
		if math.IsNaN(want) {
			t.Errorf("level %d: Go has no value at the centre cell", i)
			continue
		}
		args = []string{"-valonly", "-geoloc"}
		if i > 0 {
			args = append(args, "-overview", strconv.Itoa(i))
		}
		args = append(args, path, strconv.FormatFloat(x, 'f', -1, 64), strconv.FormatFloat(y+offset, 'f', -1, 64))
		text := strings.TrimSpace(gdal(t, "gdallocationinfo", args...))
		v, err := strconv.ParseFloat(text, 64)
		if err != nil {
			t.Errorf("level %d: GDAL answered %q", i, text)
			continue
		}
		if v *= l.ScaleFactor; math.Abs(v-want) > 1e-6*math.Max(1, math.Abs(want)) {
			t.Errorf("level %d at (%g, %g): GDAL reads %g, Go %g", i, x, y+offset, v, want)
		}
	}
	t.Logf("%s: %d levels, every value as Go reads it", filepath.Base(path), 1+len(levels))
}
