package consistency

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/solomonsealed/geozarr-go/cogsrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

const (
	etopoFile   = "ETOPO1_Ice_g.tif"
	etopoSHA256 = "e4c4d8a98aba483012ebafd304942d09e4b880e1e596016573493c1b9536ddb3"
)

// TestPublicETOPO1MatchesGDAL ingests sampled windows of NOAA's authoritative
// grid-registered ETOPO1 ice surface into a local repository, then reopens
// the exact committed snapshot. See public-etopo1.md for the independent
// GDAL recorder and the dataset's provenance.
func TestPublicETOPO1MatchesGDAL(t *testing.T) {
	dir := os.Getenv("UTM_ETOPO1_DIR")
	if dir == "" {
		t.Skip("set UTM_ETOPO1_DIR to the local NOAA ETOPO1 file and GDAL reference directory")
	}
	ctx := t.Context()
	f, err := os.Open(filepath.Join(dir, etopoFile))
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("hash ETOPO1: %v, close: %v", err, closeErr)
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != etopoSHA256 {
		t.Fatalf("ETOPO1 SHA-256 %s, want %s", got, etopoSHA256)
	}
	var manifest struct {
		Source, SHA256, GDAL, PROJ string
		Transform                  [6]float64
		Targets                    []gdalWarp
	}
	raw, err := os.ReadFile(filepath.Join(dir, "etopo1_reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Source != etopoFile || manifest.SHA256 != etopoSHA256 || manifest.GDAL == "" || manifest.PROJ == "" {
		t.Fatal("reference does not identify the pinned NOAA source and GDAL/PROJ")
	}

	ds, err := cogsrc.Open(ctx, zarr.NewLocalStoreReadOnly(dir), etopoFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The TIFF omits a CRS. Use the horizontal and sea-level vertical
	// datums NOAA documents and preserve them in the layer.
	frame := space.Frame{Horizontal: space.WGS84, Vertical: "sea level"}
	raster, err := source.NewRaster(ctx, ds, cogsrc.DataName, &source.RasterOptions{CRS: space.LonLatCRS(), Frame: &frame})
	if err != nil {
		t.Fatal(err)
	}
	grid := raster.Grid()
	if grid.Cols != 21601 || grid.Rows != 10801 || grid.CRS.Code != "EPSG:4326" || !grid.CRS.IsGeographic() {
		t.Fatalf("source grid is %d by %d, CRS %v", grid.Cols, grid.Rows, grid.CRS)
	}
	const spacing = 1.0 / 60
	// The node centres are exactly at the poles and antimeridian. Check
	// the edges independently of the file's PixelIsPoint metadata.
	wantTransform := [6]float64{spacing, 0, -180 - spacing/2, 0, -spacing, 90 + spacing/2}
	gdalTransform := [6]float64{manifest.Transform[1], manifest.Transform[2], manifest.Transform[0], manifest.Transform[4], manifest.Transform[5], manifest.Transform[3]}
	for i, want := range wantTransform {
		if !(math.Abs(grid.Transform[i]-want) <= 1e-9 && math.Abs(gdalTransform[i]-want) <= 1e-9) {
			t.Fatalf("registration coefficient %d: Go %g, GDAL %g, want %g", i, grid.Transform[i], gdalTransform[i], want)
		}
	}

	st := storage.NewLocal(filepath.Join(t.TempDir(), "repo"))
	db, err := utmdb.Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	layer := utmdb.Layer{
		Name: "etopo1", DataType: "float32", Units: "m", Native: space.M100,
		VerticalDatum: frame.Vertical, SpatialChunk: 250,
		Provenance: map[string]any{
			"dataset": "NOAA ETOPO1 Ice Surface, grid registered",
			"doi":     "10.7289/V5C8276M",
			"sha256":  etopoSHA256,
		},
	}
	if err := db.CreateLayer(ctx, layer); err != nil {
		t.Fatal(err)
	}

	if len(manifest.Targets) != len(space.Zones()) {
		t.Fatalf("reference has %d windows, want %d", len(manifest.Targets), len(space.Zones()))
	}
	var patches []utmdb.Patch
	windows := make([]space.Window, len(manifest.Targets))
	seen := map[space.Zone]bool{}
	for i, target := range manifest.Targets {
		w := target.window(t)
		if w.Level != layer.Native || w.Rows != 80 || w.Cols != 80 || target.Kernel != "bilinear" ||
			target.File != fmt.Sprintf("etopo1_%s.bin", w.Zone) || seen[w.Zone] {
			t.Fatalf("unexpected or duplicate reference window: %+v", target)
		}
		seen[w.Zone] = true
		if all, _ := w.Held(); !all {
			t.Fatalf("reference window in %s is not wholly in the zone", w.Zone)
		}
		box, err := w.Grid().Bounds()
		if err != nil {
			t.Fatalf("%s reference bounds: %v", w.Zone, err)
		}
		patches = append(patches, utmdb.Patch{Layer: layer.Name, Source: clipped{raster, box}})
		windows[i] = w
	}
	res, err := db.Update(ctx, &utmdb.UpdateOptions{
		Message: "ETOPO1 sampled in all zones", MaxChunks: 4 * len(windows), Concurrency: 4,
	}, patches...)
	if err != nil {
		t.Fatal(err)
	}
	if res.Snapshot == (icechunk.SnapshotID{}) || len(res.Chunks) != len(space.Zones()) {
		t.Fatalf("expected a committed update across all zones, got %+v", res)
	}

	r, err := utmdb.OpenReader(ctx, st, nil, icechunk.AtSnapshot(res.Snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if r.SnapshotID() != res.Snapshot {
		t.Fatal("readback did not open the committed snapshot")
	}
	cells, populated, mismatch := 0, 0, 0
	var sum, sumSquares, worst float64
	for i, target := range manifest.Targets {
		w := windows[i]
		if res.Chunks[w.Zone] == 0 {
			t.Fatalf("no update chunks written in %s", w.Zone)
		}
		piece, err := r.ReadWindow(ctx, layer.Name, w, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := piece.Float64s()
		want, err := os.ReadFile(filepath.Join(dir, target.File))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != w.Len() || len(want) != w.Len()*4 {
			t.Fatalf("unexpected number of cells in %s", w.Zone)
		}
		var n, bad int
		zoneWorst := 0.0
		for j, v := range got {
			expected := float64(math.Float32frombits(binary.LittleEndian.Uint32(want[j*4:])))
			if math.IsNaN(v) != math.IsNaN(expected) || math.IsInf(v, 0) || math.IsInf(expected, 0) {
				bad++
				continue
			}
			if math.IsNaN(expected) {
				continue
			}
			d := v - expected
			n++
			sum += d
			sumSquares += d * d
			zoneWorst = max(zoneWorst, math.Abs(d))
		}
		if n == 0 || bad != 0 {
			t.Errorf("%s: %d populated cells, %d mismatched mask/invalid cells", w.Zone, n, bad)
		}
		populated += n
		mismatch += bad
		cells += len(got)
		worst = max(worst, zoneWorst)
		t.Logf("%s: %d cells, %d populated, max |Go-GDAL| %.5f m, %d mask mismatches", w.Zone, len(got), n, zoneWorst, bad)
	}
	if populated == 0 || populated != cells {
		t.Fatalf("expected valid ETOPO1 elevations in every sample cell, got %d of %d", populated, cells)
	}
	mean := sum / float64(populated)
	rms := math.Sqrt(sumSquares / float64(populated))
	t.Logf("%s, PROJ %s: pinned snapshot %s, %d zones, %d cells, %d populated, mean %.6f m, RMS %.6f m, max %.6f m, %d mask mismatches",
		manifest.GDAL, manifest.PROJ, res.Snapshot, len(seen), cells, populated, mean, rms, worst, mismatch)
	// With a 100 m target and these latitudes, the raster cells are coarser
	// than the target on both axes. Both tools use bilinear interpolation
	// without their different downsampling kernels. Allow the small mesh
	// approximation and float32 rounding, far below ETOPO1's metre values.
	if mismatch != 0 || math.Abs(mean) > 0.01 || worst > 0.1 {
		t.Errorf("independent reference differs: mean %.6f m, max %.6f m, %d mask mismatches", mean, worst, mismatch)
	}
}
