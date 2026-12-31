package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

type polarPixels struct{ base float32 }

func (polarPixels) Levels() []cog.Size { return nil }
func (p polarPixels) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	data := make([]byte, 4*w.Width*w.Height)
	for y := range w.Height {
		for x := range w.Width {
			v := p.base + float32(w.Row+y)*0.01 + float32(w.Col+x)*0.001
			binary.LittleEndian.PutUint32(data[(y*w.Width+x)*4:], math.Float32bits(v))
		}
	}
	return &zarr.NDArray{Shape: []uint64{1, uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("float32"), Data: data}, nil
}

// Two whole original-shape neighboring tiles straddle the 80-degree south
// longitude-spacing change and the UTM/UPS divide. The test does no clipping.
func makeFullFixture(t *testing.T) (string, string, string, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	tiles := filepath.Join(dir, "tiles")
	var catalog, downloads bytes.Buffer
	var first string
	for _, item := range []struct{ lat, width int }{{-80, 1200}, {-81, 720}} {
		lat, lon := item.lat, 0
		stem := fmt.Sprintf("Copernicus_DSM_COG_10_S%02d_00_E000_00_DEM", -lat)
		key := stem + "/" + stem + ".tif"
		path := filepath.Join(tiles, key)
		if first == "" {
			first = path
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		dx, dy := 1/float64(item.width), 1.0/3600
		spec := cog.Spec{Width: item.width, Height: 3600, Bands: 1, BlockSize: 128, DataType: "float32",
			EPSG: 4326, PixelIsPoint: true, Compress: cog.Deflate, NoData: math.NaN(),
			Transform: [6]float64{-dx / 2, dx, 0, float64(lat+1) + dy/2, 0, -dy},
			Overviews: cog.Overviews{Mode: cog.OverviewsNone}, Concurrency: 2}
		if err := errors.Join(cog.Write(t.Context(), cog.NewFileOutput(f), spec, polarPixels{float32(lat + 100)}), f.Close()); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		rec := glo30catalog.Tile{Key: key, Size: uint64(len(data)), ETag: "fixture-tag", Modified: "2022-05-09T14:46:35.000Z", Lat: &lat, Lon: &lon}
		if err := json.NewEncoder(&catalog).Encode(rec); err != nil {
			t.Fatal(err)
		}
		if err := json.NewEncoder(&downloads).Encode(map[string]any{"key": key, "size": len(data), "etag": rec.ETag, "sha256": digest(data)}); err != nil {
			t.Fatal(err)
		}
	}
	catPath, dlPath := filepath.Join(dir, "catalog.jsonl"), filepath.Join(dir, "downloads.jsonl")
	if err := os.WriteFile(catPath, catalog.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dlPath, downloads.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return tiles, catPath, digest(catalog.Bytes()), dlPath, digest(downloads.Bytes()), first
}

type interruptAtCommit struct {
	cancel context.CancelFunc
	stage  string
	before func() // called at each commit of an earlier stage, if set
	events []progressEvent
}

func (w *interruptAtCommit) Write(data []byte) (int, error) {
	var e progressEvent
	if err := json.Unmarshal(data, &e); err == nil {
		w.events = append(w.events, e)
		if e.Stage == w.stage && e.Event == "committed" {
			w.cancel()
		} else if e.Event == "committed" && w.before != nil {
			w.before()
		}
	}
	return len(data), nil
}

func TestFullLocalCatalogResume(t *testing.T) {
	ctx := t.Context()
	tiles, cat, catHash, dl, dlHash, asset := makeFullFixture(t)
	repo := filepath.Join(t.TempDir(), "world")
	planArgs := []string{"full-plan", "-catalog", cat, "-catalog-sha256", catHash, "-downloads", dl, "-downloads-sha256", dlHash,
		"-tiles", tiles, "-repo", repo,
		"-max-input-bytes", "32768", "-max-chunks", "1000", "-max-repo-bytes", "536870912", "-max-repo-objects", "4096",
		"-max-verify-bytes", "67108864", "-max-local-range-bytes", "1073741824", "-max-local-range-reads", "2000000",
		"-max-open-files", "4", "-max-tiles-per-window", "512", "-cache-tiles", "2", "-zone-concurrency", "1", "-chunk-concurrency", "2", "-timeout", "10m"}
	var out, again bytes.Buffer
	if err := run(ctx, planArgs, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, planArgs, &again, io.Discard); err != nil || !bytes.Equal(out.Bytes(), again.Bytes()) {
		t.Fatalf("plan not deterministic: %v", err)
	}
	lock := out.Bytes()
	var p ingestPlan
	if err := decodeJSON(lock, &p); err != nil {
		t.Fatal(err)
	}
	if p.Full == nil || p.chunkCells() != 1000 || len(p.Full.LayerZones) != 62 || len(p.Full.Candidates) != 62 ||
		p.Full.Tiles != 2 || !slices.Contains(p.Zones, space.UPSSouth) || !slices.Contains(p.Zones, space.Zone(31)) ||
		p.OverviewBound == 0 || p.OverviewBound >= p.NativeChunks*4 {
		t.Fatalf("unexpected full plan: %v zones %v native %d overview %d", p.Full, p.Zones, p.NativeChunks, p.OverviewBound)
	}
	t.Logf("full subset, zones %v, %d native and %d overview candidates", p.Zones, p.NativeChunks, p.OverviewBound)
	planPath := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planPath, lock, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "-catalog", cat, "-downloads", dl, "-tiles", tiles, "-repo", repo, "-plan", planPath, "-plan-sha256", digest(lock)}
	// Reject a relocated repository, changed complete download manifest,
	// missing data, and changed-size tile before creating any output.
	wrong := slices.Clone(args)
	wrong[8] = filepath.Join(filepath.Dir(repo), "wrong")
	if err := run(ctx, wrong, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted a relocated repository")
	}
	if _, err := os.Stat(wrong[8]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("relocated repo created: %v", err)
	}
	manifest, err := os.ReadFile(dl)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dl, append(bytes.Clone(manifest), '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, args, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted changed downloads manifest")
	}
	if err := os.WriteFile(dl, manifest, 0600); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(asset)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(asset, int64(len(body)-1)); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, args, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted changed tile size")
	}
	if _, err := os.Stat(repo); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preflight created repo: %v", err)
	}
	if err := os.WriteFile(asset, body, 0600); err != nil {
		t.Fatal(err)
	}
	// Cancel immediately after the first durable native commit.
	cut, cancel := context.WithCancel(ctx)
	defer cancel()
	bar := &interruptAtCommit{stage: "native_ingest", cancel: cancel}
	var result bytes.Buffer
	if err := run(cut, args, &result, bar); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupt native: %v (%s)", err, result.String())
	}
	db, err := utmdb.Open(ctx, storage.NewLocal(repo), nil)
	if err != nil {
		t.Fatal(err)
	}
	h, err := inspectHistory(ctx, db, &p, digest(lock))
	if err != nil || len(h.completed) != 1 || h.nativeTag || len(h.overviewZones) != 0 {
		t.Fatalf("partial native %+v (%v)", h, err)
	}
	first := h.native
	// A same-size edit passes file metadata preflight, but the unfinished
	// zone must fail its SHA-256 check before committing native data.
	bad := bytes.Clone(body)
	bad[len(bad)-1] ^= 1
	if err := os.WriteFile(asset, bad, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, args, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted edited downloaded tile")
	}
	h, err = inspectHistory(ctx, db, &p, digest(lock))
	if err != nil || h.native != first || len(h.completed) != 1 || h.nativeTag {
		t.Fatalf("edited input changed durable native state: %+v (%v)", h, err)
	}
	if err := os.WriteFile(asset, body, 0600); err != nil {
		t.Fatal(err)
	}
	// Resume native, interrupt after one overview checkpoint. After each native
	// zone, a renamed copy gives the tile another inode number, as exFAT can do
	// to a tile that nobody touched.
	stat, err := os.Stat(asset)
	if err != nil {
		t.Fatal(err)
	}
	renumber := func() {
		if err := errors.Join(os.WriteFile(asset+".new", body, 0600), os.Chtimes(asset+".new", stat.ModTime(), stat.ModTime()),
			os.Rename(asset+".new", asset)); err != nil {
			t.Error(err)
		}
	}
	cut2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	bar2 := &interruptAtCommit{stage: "overview_rebuild", cancel: cancel2, before: renumber}
	result.Reset()
	if err := run(cut2, args, &result, bar2); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupt overview: %v (%s)", err, result.String())
	}
	h, err = inspectHistory(ctx, db, &p, digest(lock))
	if err != nil || len(h.completed) != len(p.Zones) || !h.nativeTag || len(h.overviewZones) != 1 || h.overviewed || h.finalTag {
		t.Fatalf("partial overview %+v (%v)", h, err)
	}
	checkpoint := h.final
	native := h.native
	// Finish only unfinished overview zones and publish the full marker.
	result.Reset()
	if err := run(ctx, args, &result, io.Discard); err != nil {
		t.Fatalf("finish: %v (%s)", err, result.String())
	}
	var res runResult
	if err := json.Unmarshal(result.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.LocalSource == nil || res.LocalSource.RangeReads != 0 || res.LocalSource.VerifyBytes != 0 || res.NativeSnapshot != native.String() {
		t.Fatalf("overview-only resume reread source or moved native: %+v", res)
	}
	h, err = inspectHistory(ctx, db, &p, digest(lock))
	if err != nil || !h.finalTag || !h.overviewed || len(h.overviewZones) != len(p.Zones) || h.native != native || h.final.String() != res.FinalSnapshot {
		t.Fatalf("completed %+v (%v)", h, err)
	}
	foundFirst, foundCheckpoint := false, false
	for si, err := range db.Repository().Ancestry(ctx, icechunk.AtBranch("main")) {
		if err != nil {
			t.Fatal(err)
		}
		foundFirst = foundFirst || si.ID == first
		foundCheckpoint = foundCheckpoint || si.ID == checkpoint
	}
	if !foundFirst || !foundCheckpoint {
		t.Fatal("resume lost committed ancestry")
	}
	if r, err := db.RebuildOverviews(ctx, layerName, nil); err != nil || r.Snapshot != (icechunk.SnapshotID{}) {
		t.Fatalf("whole-layer rebuild after marker: %+v %v", r, err)
	}
	r, err := db.Reader(ctx, icechunk.AtTag(res.FinalTag))
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range []struct {
		zone         space.Zone
		lat          float64
		south, width int
	}{{31, -79.5, -80, 1200}, {space.UPSSouth, -80.5, -81, 720}} {
		x, y, err := sample.zone.CRS().Forward(0.5, sample.lat)
		if err != nil {
			t.Fatal(err)
		}
		for _, level := range append([]space.Level{space.M25}, space.M25.Overviews()...) {
			layout := space.Layout{Zone: sample.zone, Level: level}
			row, col, ok := layout.CellOf(x, y)
			if !ok {
				t.Fatal("sample outside grid")
			}
			piece, err := r.ReadWindow(ctx, layerName, space.Window{Zone: sample.zone, Level: level, Row: row, Col: col, Rows: 1, Cols: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			cx, cy := layout.CellCentre(row, col)
			lon, lat, err := sample.zone.CRS().Inverse(cx, cy)
			if err != nil {
				t.Fatal(err)
			}
			want := float64(sample.south+100) + (float64(sample.south+1)-lat)*3600*.01 + lon*float64(sample.width)*.001
			got := piece.Float64s()[0]
			if math.IsNaN(got) || math.Abs(got-want) > .10 {
				t.Fatalf("zone %s level %s: got %g want %g", sample.zone, level, got, want)
			}
		}
	}
	before := fileDigests(t, repo)
	result.Reset()
	if err := run(ctx, args, &result, io.Discard); err != nil || !reflect.DeepEqual(before, fileDigests(t, repo)) {
		t.Fatalf("idempotent run changed repo: %v", err)
	}
	t.Logf("completed %s: %+v", res.FinalSnapshot, res.Overview)
}

func TestFullRepositoryLock(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "world")
	caps := limits{OutputBytes: 4096, Objects: 16}
	b, release, err := claimRepository(repo, []byte("plan"), caps, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := claimRepository(repo, []byte("plan"), caps, true); err == nil {
		t.Fatal("concurrent claim accepted")
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	_, release, err = claimRepository(repo, []byte("plan"), caps, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if n, count := b.usage(); n != 4 || count < 2 {
		t.Fatalf("incorrect bookkeeping %d %d", n, count)
	}
}
