package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/source/glo30"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

type flatPolar struct{}

func (flatPolar) Levels() []cog.Size { return nil }
func (flatPolar) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	data := make([]byte, w.Width*w.Height*4)
	for i := range w.Width * w.Height {
		binary.LittleEndian.PutUint32(data[i*4:], math.Float32bits(42))
	}
	return &zarr.NDArray{Shape: []uint64{1, uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("float32"), Data: data}, nil
}

// Keep the transaction fixture small while using the real router to sample
// every cell in the resulting candidate chunks.
type localProof struct {
	*glo30.LocalRouter
	box space.Box
}

func (p localProof) Bounds(ctx context.Context) (space.Box, error) { return p.box, ctx.Err() }
func (p localProof) CoverageAt(ctx context.Context, _ space.Level) ([]space.Box, error) {
	return []space.Box{p.box}, ctx.Err()
}

func TestDirectDownloadedSource(t *testing.T) {
	// Exact public 10-arcsecond longitude, 1-arcsecond latitude lattice.
	const stem = "Copernicus_DSM_COG_10_S86_00_E000_00_DEM"
	key := stem + "/" + stem + ".tif"
	dir := t.TempDir()
	tiles := filepath.Join(dir, "tiles")
	path := filepath.Join(tiles, key)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	spec := cog.Spec{Width: 360, Height: 3600, Bands: 1, BlockSize: 128, DataType: "float32", EPSG: 4326, PixelIsPoint: true, Compress: cog.Deflate, NoData: math.NaN(), Transform: [6]float64{-0.5 / 360, 1.0 / 360, 0, -85 + 0.5/3600, 0, -1.0 / 3600}, Overviews: cog.Overviews{Mode: cog.OverviewsNone}}
	if err := cog.Write(t.Context(), cog.NewFileOutput(f), spec, flatPolar{}); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lat, lon := -86, 0
	catalog, err := json.Marshal(glo30catalog.Tile{Key: key, Size: uint64(len(raw)), ETag: "catalog-tag", Modified: "2022-05-09T14:46:35.000Z", Lat: &lat, Lon: &lon})
	if err != nil {
		t.Fatal(err)
	}
	catalog = append(catalog, '\n')
	downloads, err := json.Marshal(map[string]any{"key": key, "size": len(raw), "etag": "catalog-tag", "sha256": sha(raw)})
	if err != nil {
		t.Fatal(err)
	}
	downloads = append(downloads, '\n')
	opts := sourceOptions{Catalog: filepath.Join(dir, "catalog.jsonl"), Downloads: filepath.Join(dir, "downloads.jsonl"), Tiles: tiles, VerifyBytes: uint64(len(raw)), RangeReads: 100, RangeBytes: 1 << 20}
	if err := os.WriteFile(opts.Catalog, catalog, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opts.Downloads, downloads, 0600); err != nil {
		t.Fatal(err)
	}
	plan := &fullPlanInfo{CatalogSHA: sha(catalog), DownloadsSHA: sha(downloads), CatalogBytes: uint64(len(catalog)), DownloadsBytes: uint64(len(downloads)), Tiles: 1, SourceBytes: uint64(len(raw))}
	router, err := openComparisonSource(t.Context(), plan, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer router.Close()
	zone := space.UPSSouth
	x, y, err := zone.CRS().Forward(0.5, -85.5)
	if err != nil {
		t.Fatal(err)
	}
	lay := space.Layout{Zone: zone, Level: space.M25}
	row, col, ok := lay.CellOf(x, y)
	if !ok {
		t.Fatal("sample point outside grid")
	}
	w := space.Window{Zone: zone, Level: space.M25, Row: row, Col: col, Rows: 16, Cols: 16}
	actual := make([]float64, w.Len())
	for i := range actual {
		actual[i] = 42
	}
	sample, err := compareWindow(t.Context(), router, w, actual)
	if err != nil || sample.ValidCells != 256 || sample.InvalidCells != 0 || sample.MaxAbsError != 0 {
		t.Fatalf("direct comparison: %+v %v", sample, err)
	}
	stats := router.Stats()
	if stats.VerifiedTiles != 1 || stats.VerifyBytes != uint64(len(raw)) || stats.RangeReads == 0 || stats.RangeBytes == 0 {
		t.Fatalf("wrong actual read stats %+v", stats)
	}
	// Exercise the pinned-reader comparison path on an actual native commit.
	repoPath := filepath.Join(dir, "world")
	db, err := utmdb.Create(t.Context(), storage.NewLocal(repoPath), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(t.Context(), utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", Native: space.M25, SpatialChunk: 250, VerticalDatum: "EGM2008", Zones: []space.Zone{zone}}); err != nil {
		t.Fatal(err)
	}
	proof := localProof{LocalRouter: router, box: space.Box{West: 0.499, East: 0.501, South: -85.501, North: -85.499}}
	native, err := db.Ingest(t.Context(), utmdb.Patch{Layer: "dem", Source: proof}, &utmdb.IngestOptions{Source: "direct-test", Lock: catalog, Zones: []space.Zone{zone}, Tag: "native"})
	if err != nil {
		t.Fatal(err)
	}
	disk, err := collectInventory(t.Context(), repoPath)
	if err != nil {
		t.Fatal(err)
	}
	session, err := db.Repository().ReadonlySession(t.Context(), icechunk.AtSnapshot(native.Tagged))
	if err != nil {
		t.Fatal(err)
	}
	layout, err := inspectLayout(session)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := scanSnapshot(t.Context(), session, layout, disk, false)
	if err != nil {
		t.Fatal(err)
	}
	comparison, err := compareSources(t.Context(), localReader{local: storage.NewLocal(repoPath)}, nil, native.Tagged, &report{Layout: layout, Final: snap, Lock: lockReport{FullCatalog: plan}}, opts)
	if err != nil || comparison.ValidCells == 0 || len(comparison.Samples) != 1 || len(comparison.EmptyZones) != 61 || comparison.VerifiedTiles != 1 {
		t.Fatalf("pinned source comparison: %+v %v", comparison, err)
	}
	actual[17] = 43
	if _, err := compareWindow(t.Context(), router, w, actual); err == nil || !strings.Contains(err.Error(), "float32 elevation differs") {
		t.Fatalf("accepted changed height: %v", err)
	}
	actual[17] = math.NaN()
	if _, err := compareWindow(t.Context(), router, w, actual); err == nil || !strings.Contains(err.Error(), "validity differs") {
		t.Fatalf("accepted changed validity: %v", err)
	}
	actual[17] = 42
	// A fresh reader must reserve the full SHA-256 verification and range I/O
	// before touching any source payload, even if a sample needs only 256 cells.
	for name, limit := range map[string]sourceOptions{"hash cap": {Catalog: opts.Catalog, Downloads: opts.Downloads, Tiles: opts.Tiles, VerifyBytes: opts.VerifyBytes - 1, RangeReads: opts.RangeReads, RangeBytes: opts.RangeBytes}, "range cap": {Catalog: opts.Catalog, Downloads: opts.Downloads, Tiles: opts.Tiles, VerifyBytes: opts.VerifyBytes, RangeReads: opts.RangeReads, RangeBytes: 1}} {
		t.Run(name, func(t *testing.T) {
			r, err := openComparisonSource(t.Context(), plan, limit)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if _, err := compareWindow(t.Context(), r, w, actual); err == nil {
				t.Fatal("accepted source above I/O cap")
			}
		})
	}
	modified := *plan
	modified.DownloadsSHA = strings.Repeat("1", 64)
	if _, err := openComparisonSource(t.Context(), &modified, opts); err == nil {
		t.Fatal("accepted wrong downloads digest")
	}
	bad := append([]byte(nil), raw...)
	bad[len(bad)-1] ^= 1
	if err := os.WriteFile(path, bad, 0600); err != nil {
		t.Fatal(err)
	}
	broken, err := openComparisonSource(t.Context(), plan, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer broken.Close()
	if _, err := compareWindow(t.Context(), broken, w, actual); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("accepted changed downloaded TIFF: %v", err)
	}
}
