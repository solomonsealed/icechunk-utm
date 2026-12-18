package consistency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/solomonsealed/geozarr-go/cogsrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

const (
	pilotName = "copernicus-kvalsund"
	pilotCrop = "copernicus_N70_E023.tif"
	pilotSHA  = "9d40b8a7d9a64fabeec27bd81651edaf3b9ee1ca02924cd5ee5df9001fd2e373"
	pilotZone = space.Zone(34)
	pilotTag  = "ingest/" + pilotName + "/pilot-v1"
)

// TestCopernicusIngestPilot rehearses a single 25 m zone commit on local disk.
// It uses the Kvalsund crop from the GDAL consistency test even when UTM_LIVE
// is set. The test owns the output repository and removes it on completion.
func TestCopernicusIngestPilot(t *testing.T) {
	var dir string
	t.Run("local", func(t *testing.T) {
		ctx := t.Context()
		crop, err := os.ReadFile(path.Join("testdata", pilotCrop))
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(crop)); got != pilotSHA {
			t.Fatalf("%s SHA-256 %s, want %s", pilotCrop, got, pilotSHA)
		}
		input := zarr.NewMemoryStore()
		if err := input.Set(ctx, pilotCrop, crop); err != nil {
			t.Fatal(err)
		}
		ds, err := cogsrc.Open(ctx, input, pilotCrop, nil)
		if err != nil {
			t.Fatal(err)
		}
		frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
		raster, err := source.NewRaster(ctx, ds, cogsrc.DataName, &source.RasterOptions{Frame: &frame})
		if err != nil {
			t.Fatal(err)
		}
		// The Kvalsund envelope and zone 34 window recorded in copernicus.json.
		box := space.Box{West: 23.91445799042162, South: 70.48815537173394, East: 23.98483316285711, North: 70.5117391087778}
		target := gdalWarp{Zone: "34", Level: "25m", X0: 608600, Y1: 7825550, Size: 100, File: "copernicus_N70_E023_34.bin"}
		lock, err := json.Marshal(map[string]any{
			"asset": "Copernicus_DSM_COG_10_N70_00_E023_00_DEM", "crop": pilotCrop,
			"sha256": pilotSHA, "bytes": len(crop), "bbox": [4]float64{box.West, box.South, box.East, box.North},
			"horizontal": "EPSG:4326", "vertical": frame.Vertical, "units": "m",
			"zone": pilotZone.String(), "level": target.Level, "chunk_cells": 250,
			"kernel": "bilinear", "output_fill": "NaN",
		})
		if err != nil {
			t.Fatal(err)
		}
		layer := utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", VerticalDatum: frame.Vertical,
			Native: space.M25, SpatialChunk: 250, Zones: []space.Zone{pilotZone}}
		opts := &utmdb.IngestOptions{Source: pilotName, Lock: lock, Zones: layer.Zones, Tag: pilotTag}
		src := &pilotSource{clipped: clipped{raster, box}}

		dir = t.TempDir()
		st := &pilotStore{Local: storage.NewLocal(dir)}
		db, err := utmdb.Create(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.CreateLayer(ctx, layer); err != nil {
			t.Fatal(err)
		}
		repo := db.Repository()
		before, err := repo.LookupBranch(ctx, db.Branch)
		if err != nil {
			t.Fatal(err)
		}

		interruptCtx, stop := context.WithCancel(ctx)
		defer stop()
		src.interrupt = stop
		patch := utmdb.Patch{Layer: layer.Name, Source: src}
		res, err := db.Ingest(interruptCtx, patch, opts)
		if !errors.Is(err, context.Canceled) || src.fills != 2 || res == nil || len(res.Snapshots) != 0 || res.Tag != "" {
			t.Fatalf("interrupted after %d fills: result %+v, err %v", src.fills, res, err)
		}
		if tip, err := repo.LookupBranch(ctx, db.Branch); err != nil || tip != before {
			t.Fatalf("tip after interruption: %v (%v), want %v", tip, err, before)
		}
		if tags, err := repo.ListTags(ctx); err != nil || len(tags) != 0 {
			t.Fatalf("tags after interruption: %v (%v)", tags, err)
		}
		lockKey := utmdb.LockKey(pilotName, fmt.Sprintf("%x", sha256.Sum256(lock)))
		if stored, err := st.Get(ctx, lockKey, nil); err != nil || !bytes.Equal(stored, lock) {
			t.Fatalf("source lock after interruption: %q (%v)", stored, err)
		}

		// Reopen from disk, with a fresh source wrapper and counters.
		start := time.Now()
		st = &pilotStore{Local: storage.NewLocal(dir)}
		db, err = utmdb.Open(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		src = &pilotSource{clipped: src.clipped}
		patch.Source = src
		res, err = db.Ingest(ctx, patch, opts)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, ok := res.Snapshots[pilotZone]
		if !ok || len(res.Snapshots) != 1 || res.Chunks[pilotZone] == 0 || res.Tag != pilotTag || res.Tagged != snapshot {
			t.Fatalf("resumed ingest: %+v", res)
		}
		t.Logf("resumed: source=%d bytes, zone=%s, chunks=%d, elapsed=%s, store=%s",
			len(crop), pilotZone, res.Chunks[pilotZone], elapsed, st.counts())
		fills, puts := src.fills, st.puts.Load()
		res, err = db.Ingest(ctx, patch, opts)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.Skipped, opts.Zones) || len(res.Snapshots) != 0 || res.Tagged != snapshot ||
			src.fills != fills || st.puts.Load() != puts {
			t.Fatalf("repeat ingest wrote or re-read: %+v, fills %d -> %d, puts %d -> %d",
				res, fills, src.fills, puts, st.puts.Load())
		}

		start = time.Now()
		reader, err := db.Reader(ctx, icechunk.AtTag(pilotTag))
		if err != nil {
			t.Fatal(err)
		}
		if reader.SnapshotID() != snapshot {
			t.Fatalf("tag %s points at %v, want %v", pilotTag, reader.SnapshotID(), snapshot)
		}
		if mismatches := target.check(t, reader, layer.Name, target.window(t), 0.05); mismatches != 0 {
			t.Errorf("readback has %d mask differences against GDAL", mismatches)
		}
		t.Logf("readback and GDAL replay: %s", time.Since(start))
		pilotInventory(t, dir)
	})
	if dir != "" {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pilot repository %s was not removed: %v", dir, err)
		}
	}
}

type pilotSource struct {
	clipped
	fills     int
	interrupt context.CancelFunc
}

func (s *pilotSource) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	s.fills++
	if s.interrupt != nil && s.fills == 2 {
		s.interrupt()
		return ctx.Err()
	}
	return s.clipped.Fill(ctx, w, dst, valid)
}

type pilotStore struct {
	*storage.Local
	gets, puts, readBytes, writtenBytes atomic.Int64
}

func (s *pilotStore) Get(ctx context.Context, key string, opts *storage.GetOptions) ([]byte, error) {
	data, err := s.Local.Get(ctx, key, opts)
	s.gets.Add(1)
	s.readBytes.Add(int64(len(data)))
	return data, err
}

func (s *pilotStore) GetVersion(ctx context.Context, key string) ([]byte, string, error) {
	data, version, err := s.Local.GetVersion(ctx, key)
	s.gets.Add(1)
	s.readBytes.Add(int64(len(data)))
	return data, version, err
}

func (s *pilotStore) Put(ctx context.Context, key string, data []byte, opts *storage.PutOptions) (string, error) {
	version, err := s.Local.Put(ctx, key, data, opts)
	s.puts.Add(1)
	s.writtenBytes.Add(int64(len(data)))
	return version, err
}

func (s *pilotStore) counts() string {
	return fmt.Sprintf("%d gets (%d bytes), %d puts (%d attempted bytes)",
		s.gets.Load(), s.readBytes.Load(), s.puts.Load(), s.writtenBytes.Load())
}

func pilotInventory(t *testing.T, dir string) {
	t.Helper()
	var files, manifests int
	var bytes, manifestBytes int64
	if err := fs.WalkDir(os.DirFS(dir), ".", func(key string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files++
		bytes += info.Size()
		if strings.HasPrefix(key, "manifests/") {
			manifests++
			manifestBytes += info.Size()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("after readback: %d files, %d bytes, %d manifests (%d bytes)", files, bytes, manifests, manifestBytes)
}
