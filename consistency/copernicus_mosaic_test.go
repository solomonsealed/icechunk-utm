package consistency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

type mosaicLock struct {
	Version    string             `json:"version"`
	Tiles      []source.LockedCOG `json:"tiles"`
	Native     string             `json:"native"`
	ChunkCells uint64             `json:"chunk_cells"`
	Vertical   string             `json:"vertical"`
	Kernel     string             `json:"kernel"`
}

type interruptedMosaic struct {
	*source.COGMosaic
	stop  context.CancelFunc
	fills map[space.Zone]int
}

func (m *interruptedMosaic) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	m.fills[w.Zone]++
	if m.stop != nil && w.Zone == 35 {
		m.stop()
		return ctx.Err()
	}
	return m.COGMosaic.Fill(ctx, w, dst, valid)
}

// Two adjacent PixelIsPoint COGs, with a shared post at the 34/35 boundary,
// are one committed source per zone. An interrupted second zone can resume
// without reworking the committed first zone.
func TestCopernicusMosaicIngest(t *testing.T) {
	ctx := t.Context()
	fixtures := filepath.Join("testdata", "copernicus-mosaic")
	lockBytes, err := os.ReadFile(filepath.Join(fixtures, "lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lock mosaicLock
	if err := json.Unmarshal(lockBytes, &lock); err != nil || lock.Version != "local-cog-mosaic-v1" ||
		lock.Native != "25m" || lock.Kernel != "bilinear" || lock.Vertical != "EGM2008" || len(lock.Tiles) != 2 {
		t.Fatalf("wrong source lock: %+v, %v", lock, err)
	}
	// Copy the tiny fixtures to an owned directory so changed and missing
	// input refusal can be checked between the interrupted and resumed run.
	dir := t.TempDir()
	var capBytes int64
	for _, a := range lock.Tiles {
		raw, err := os.ReadFile(filepath.Join(fixtures, a.Key))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, a.Key), raw, 0600); err != nil {
			t.Fatal(err)
		}
		capBytes += a.Size
	}
	open := func() (*source.COGMosaic, error) {
		return source.OpenLocalCOGMosaic(ctx, dir, lock.Tiles, capBytes)
	}
	m, err := open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.OpenLocalCOGMosaic(ctx, dir, lock.Tiles, capBytes-1); err == nil {
		t.Fatal("accepted an input above its byte cap")
	}
	for name, bad := range map[string]source.LockedCOG{
		"invalid key": {Key: "../" + lock.Tiles[0].Key, Size: lock.Tiles[0].Size, SHA256: lock.Tiles[0].SHA256},
		"invalid sha": {Key: lock.Tiles[0].Key, Size: lock.Tiles[0].Size, SHA256: "invalid"},
		"wrong size":  {Key: lock.Tiles[0].Key, Size: lock.Tiles[0].Size - 1, SHA256: lock.Tiles[0].SHA256},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := source.OpenLocalCOGMosaic(ctx, dir, []source.LockedCOG{bad}, capBytes); err == nil {
				t.Fatal("invalid input accepted")
			}
		})
	}
	if _, err := source.OpenLocalCOGMosaic(ctx, dir, []source.LockedCOG{lock.Tiles[0], lock.Tiles[0]}, capBytes*2); err == nil {
		t.Fatal("duplicate input accepted")
	}

	st := &pilotStore{Local: storage.NewLocal(t.TempDir())}
	db, err := utmdb.Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	zones := []space.Zone{34, 35}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", Native: space.M25,
		SpatialChunk: lock.ChunkCells, VerticalDatum: lock.Vertical, Zones: zones}); err != nil {
		t.Fatal(err)
	}
	before, err := db.Repository().LookupBranch(ctx, db.Branch)
	if err != nil {
		t.Fatal(err)
	}
	const tag = "ingest/copernicus-mosaic/local-v1"
	opts := &utmdb.IngestOptions{Source: "copernicus-mosaic", Lock: lockBytes, Zones: zones, Tag: tag}
	canceled, stop := context.WithCancel(ctx)
	defer stop()
	cut := &interruptedMosaic{COGMosaic: m, stop: stop, fills: map[space.Zone]int{}}
	patch := utmdb.Patch{Layer: "dem", Source: cut}
	res, err := db.Ingest(canceled, patch, opts)
	if !errors.Is(err, context.Canceled) || res == nil || len(res.Snapshots) != 1 || res.Chunks[34] == 0 || cut.fills[35] != 1 || res.Tag != "" {
		t.Fatalf("interrupted ingest %+v, fills %v, err %v", res, cut.fills, err)
	}
	first := res.Snapshots[34]
	t.Logf("interrupted after zone 34: %d committed chunks, fills %v", res.Chunks[34], cut.fills)
	if first == before || first == (icechunk.SnapshotID{}) {
		t.Fatal("first zone did not commit")
	}
	checkTip := func() {
		t.Helper()
		if tip, err := db.Repository().LookupBranch(ctx, db.Branch); err != nil || tip != first {
			t.Fatalf("interrupted zone changed tip: %v, %v", tip, err)
		}
	}
	checkTip()
	if tags, err := db.Repository().ListTags(ctx); err != nil || len(tags) != 0 {
		t.Fatalf("interrupted ingest tags %v, %v", tags, err)
	}
	key := utmdb.LockKey(opts.Source, fmt.Sprintf("%x", sha256.Sum256(lockBytes)))
	if got, err := st.Get(ctx, key, nil); err != nil || !bytes.Equal(got, lockBytes) {
		t.Fatalf("persisted source lock differs: %v", err)
	}

	changed := filepath.Join(dir, lock.Tiles[0].Key)
	original, err := os.ReadFile(changed)
	if err != nil {
		t.Fatal(err)
	}
	w := mosaicSeamWindow()
	values, valid := make([]float64, w.Len()), make([]bool, w.Len())
	if err := m.Fill(ctx, w, values, valid); err != nil {
		t.Fatal(err)
	}
	modified := slices.Clone(original)
	modified[len(modified)-1] ^= 1
	if err := os.WriteFile(changed, modified, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := open(); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("changed input accepted: %v", err)
	}
	newValues, newValid := make([]float64, w.Len()), make([]bool, w.Len())
	if err := m.Fill(ctx, w, newValues, newValid); err != nil || !slices.Equal(values, newValues) || !slices.Equal(valid, newValid) {
		t.Fatalf("a verified local mosaic changed after input mutation: %v", err)
	}
	if err := os.Remove(changed); err != nil {
		t.Fatal(err)
	}
	if _, err := open(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing input accepted: %v", err)
	}
	checkTip()
	if err := os.WriteFile(changed, original, 0600); err != nil {
		t.Fatal(err)
	}

	db, err = utmdb.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err = open()
	if err != nil {
		t.Fatal(err)
	}
	resume := &interruptedMosaic{COGMosaic: m, fills: map[space.Zone]int{}}
	patch.Source = resume
	res, err = db.Ingest(ctx, patch, opts)
	if err != nil || !slices.Equal(res.Skipped, []space.Zone{34}) || resume.fills[34] != 0 || len(res.Snapshots) != 1 ||
		res.Chunks[35] == 0 || res.Tag != tag || res.Tagged != res.Snapshots[35] {
		t.Fatalf("resumed ingest %+v, fills %v, %v", res, resume.fills, err)
	}
	second := res.Tagged
	t.Logf("resumed zone 35: %d committed chunks, skipped %v", res.Chunks[35], res.Skipped)
	var history []icechunk.SnapshotID
	for s, err := range db.Repository().Ancestry(ctx, icechunk.AtTag(tag)) {
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, s.ID)
		if s.ID == before {
			break
		}
	}
	if !slices.Equal(history, []icechunk.SnapshotID{second, first, before}) {
		t.Fatalf("want one commit per zone: %v", history)
	}
	fills, puts := resume.fills[35], st.counts().Puts
	res, err = db.Ingest(ctx, patch, opts)
	if err != nil || !slices.Equal(res.Skipped, zones) || len(res.Snapshots) != 0 || res.Tagged != second ||
		resume.fills[35] != fills || st.counts().Puts != puts {
		t.Fatalf("idempotent repeat %+v, fills %v, %v", res, resume.fills, err)
	}

	reader, err := db.Reader(ctx, icechunk.AtTag(tag))
	if err != nil {
		t.Fatal(err)
	}
	checkMosaicReference(t, reader, fixtures)
}

func mosaicSeamWindow() space.Window {
	lay := space.Layout{Zone: 34, Level: space.M25}
	row, col, _ := lay.CellOf(611475+12.5, 7824625-12.5)
	return space.Window{Zone: 34, Level: space.M25, Row: row, Col: col, Rows: 20, Cols: 20}
}

func TestCopernicusMosaicConflictingPost(t *testing.T) {
	fixtures := filepath.Join("testdata", "copernicus-mosaic")
	data, err := os.ReadFile(filepath.Join(fixtures, "reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	var reference struct {
		Conflict source.LockedCOG `json:"conflict_tile"`
	}
	if err := json.Unmarshal(data, &reference); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(filepath.Join(fixtures, "lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lock mosaicLock
	if err := json.Unmarshal(data, &lock); err != nil {
		t.Fatal(err)
	}
	assets := []source.LockedCOG{reference.Conflict}
	for _, a := range lock.Tiles {
		if a.Key == "west.tif" {
			assets = append(assets, a)
		}
	}
	m, err := source.OpenLocalCOGMosaic(t.Context(), fixtures, assets, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	w := mosaicSeamWindow()
	if err := m.Fill(t.Context(), w, make([]float64, w.Len()), make([]bool, w.Len())); err == nil || !strings.Contains(err.Error(), "conflicting overlapping COG posts") {
		t.Fatalf("conflicting shared post accepted: %v", err)
	}
}

func checkMosaicReference(t *testing.T, reader *utmdb.Reader, fixtures string) {
	t.Helper()
	var reference struct {
		GDAL    string `json:"gdal"`
		Targets []struct {
			Zone         space.Zone `json:"zone"`
			X0, Y1       float64
			Size         uint64 `json:"size"`
			File, SHA256 string
			Valid        int `json:"valid"`
		}
	}
	data, err := os.ReadFile(filepath.Join(fixtures, "reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &reference); err != nil || len(reference.Targets) != 2 {
		t.Fatalf("wrong GDAL reference: %+v, %v", reference, err)
	}
	for _, target := range reference.Targets {
		t.Run(target.Zone.String(), func(t *testing.T) {
			lay := space.Layout{Zone: target.Zone, Level: space.M25}
			r, c, ok := lay.CellOf(target.X0+12.5, target.Y1-12.5)
			if !ok || lay.XEdge(c) != target.X0 || lay.YEdge(r) != target.Y1 {
				t.Fatal("reference window is off the output grid")
			}
			w := space.Window{Zone: target.Zone, Level: space.M25, Row: r, Col: c, Rows: target.Size, Cols: target.Size}
			piece, err := reader.ReadWindow(t.Context(), "dem", w, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := piece.Float64s()
			raw, err := os.ReadFile(filepath.Join(fixtures, target.File))
			if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != target.SHA256 || len(raw) != 4*len(got) {
				t.Fatalf("invalid GDAL reference %s: %v", target.File, err)
			}
			var valid, maskDiff int
			var maxDiff, sum, squared float64
			for i, v := range got {
				want := float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:])))
				if math.IsNaN(v) != math.IsNaN(want) {
					maskDiff++
					continue
				}
				if !math.IsNaN(v) {
					d := v - want
					maxDiff, sum, squared = max(maxDiff, math.Abs(d)), sum+d, squared+d*d
					valid++
				}
			}
			t.Logf("%s: %d valid, %d mask differences, mean %.6f m, RMS %.6f m, max %.6f m", reference.GDAL,
				valid, maskDiff, sum/float64(valid), math.Sqrt(squared/float64(valid)), maxDiff)
			if maskDiff != 0 || valid != target.Valid || maxDiff > 0.01 {
				t.Fatalf("GDAL seam differs: valid %d want %d, mask %d, max %.6f m", valid, target.Valid, maskDiff, maxDiff)
			}
		})
	}
}
