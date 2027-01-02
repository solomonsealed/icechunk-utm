// Package copernicuspilot runs the fixed Kvalsund 25 m ingest experiment.
package copernicuspilot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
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
	Name         = "copernicus-kvalsund"
	Crop         = "copernicus_N70_E023.tif"
	CropSHA      = "9d40b8a7d9a64fabeec27bd81651edaf3b9ee1ca02924cd5ee5df9001fd2e373"
	Reference    = "copernicus_N70_E023_34.bin"
	referenceSHA = "11cfba0755bffb417b58fd96d42dd13b091c958658c6b7bae14f30695e05a432"
	Zone         = space.Zone(34)
	Tag          = "ingest/" + Name + "/pilot-v1"
)

var box = space.Box{West: 23.91445799042162, South: 70.48815537173394, East: 23.98483316285711, North: 70.5117391087778}

type Counts struct {
	Gets         int64 `json:"gets"`
	Puts         int64 `json:"puts"`
	ReadBytes    int64 `json:"read_bytes"`
	WrittenBytes int64 `json:"written_bytes"`
}

func (c Counts) since(before Counts) Counts {
	return Counts{c.Gets - before.Gets, c.Puts - before.Puts, c.ReadBytes - before.ReadBytes, c.WrittenBytes - before.WrittenBytes}
}

type IngestReport struct {
	SourceBytes int     `json:"source_bytes"`
	Snapshot    string  `json:"snapshot"`
	Chunks      int     `json:"chunks"`
	InitMS      float64 `json:"init_ms"`
	InterruptMS float64 `json:"interrupt_ms"`
	ResumeMS    float64 `json:"resume_ms"`
	RepeatMS    float64 `json:"repeat_ms"`
	ResumeOps   Counts  `json:"resume_ops"`
}

type clipped struct {
	*source.Raster
	fills     int
	interrupt context.CancelFunc
}

func (s *clipped) Bounds(context.Context) (space.Box, error) { return box, nil }

func (s *clipped) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	s.fills++
	if s.interrupt != nil && s.fills == 2 {
		s.interrupt()
		return ctx.Err()
	}
	return s.Raster.Fill(ctx, w, dst, valid)
}

func millis(since time.Time) float64 {
	return float64(time.Since(since)) / float64(time.Millisecond)
}

// Ingest creates a fresh single-zone repository, deliberately interrupts one
// zone write, resumes it, and checks that repeating it adds no new writes.
// counts reports the caller's attempted storage operations.
func Ingest(ctx context.Context, st storage.Storage, repoOpts *icechunk.Options, crop []byte, counts func() Counts) (*IngestReport, error) {
	if got := fmt.Sprintf("%x", sha256.Sum256(crop)); got != CropSHA {
		return nil, fmt.Errorf("%s SHA-256 %s, want %s", Crop, got, CropSHA)
	}
	input := zarr.NewMemoryStore()
	if err := input.Set(ctx, Crop, crop); err != nil {
		return nil, err
	}
	ds, err := cogsrc.Open(ctx, input, Crop, nil)
	if err != nil {
		return nil, err
	}
	frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
	raster, err := source.NewRaster(ctx, ds, cogsrc.DataName, &source.RasterOptions{Frame: &frame})
	if err != nil {
		return nil, err
	}
	lock, err := json.Marshal(map[string]any{
		"asset": "Copernicus_DSM_COG_10_N70_00_E023_00_DEM", "crop": Crop,
		"sha256": CropSHA, "bytes": len(crop), "bbox": [4]float64{box.West, box.South, box.East, box.North},
		"horizontal": "EPSG:4326", "vertical": frame.Vertical, "units": "m",
		"zone": Zone.String(), "level": "25m", "chunk_cells": 250,
		"kernel": "bilinear", "output_fill": "NaN",
	})
	if err != nil {
		return nil, err
	}
	layer := utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", VerticalDatum: frame.Vertical,
		Native: space.M25, SpatialChunk: 250, Zones: []space.Zone{Zone}}
	opts := &utmdb.IngestOptions{Source: Name, Lock: lock, Zones: layer.Zones, Tag: Tag}
	report := &IngestReport{SourceBytes: len(crop)}

	start := time.Now()
	db, err := utmdb.Create(ctx, st, repoOpts)
	if err != nil {
		return nil, err
	}
	if err := db.CreateLayer(ctx, layer); err != nil {
		return nil, err
	}
	before, err := db.Repository().LookupBranch(ctx, db.Branch)
	if err != nil {
		return nil, err
	}
	report.InitMS = millis(start)
	src := &clipped{Raster: raster}
	interruptCtx, stop := context.WithCancel(ctx)
	defer stop()
	src.interrupt = stop
	patch := utmdb.Patch{Layer: layer.Name, Source: src}
	start = time.Now()
	res, err := db.Ingest(interruptCtx, patch, opts)
	if !errors.Is(err, context.Canceled) || src.fills != 2 || res == nil || len(res.Snapshots) != 0 || res.Tag != "" {
		return nil, fmt.Errorf("interrupted after %d fills: result %+v, err %v", src.fills, res, err)
	}
	report.InterruptMS = millis(start)
	if tip, err := db.Repository().LookupBranch(ctx, db.Branch); err != nil || tip != before {
		return nil, fmt.Errorf("tip after interruption: %v (%v), want %v", tip, err, before)
	}
	if tags, err := db.Repository().ListTags(ctx); err != nil || len(tags) != 0 {
		return nil, fmt.Errorf("tags after interruption: %v (%v)", tags, err)
	}
	lockKey := utmdb.LockKey(Name, fmt.Sprintf("%x", sha256.Sum256(lock)))
	if stored, err := st.Get(ctx, lockKey, nil); err != nil || !bytes.Equal(stored, lock) {
		return nil, fmt.Errorf("source lock after interruption: %v, %v", bytes.Equal(stored, lock), err)
	}

	// A fresh repository handle observes the persisted lock and unchanged tip.
	start = time.Now()
	beforeOps := counts()
	db, err = utmdb.Open(ctx, st, repoOpts)
	if err != nil {
		return nil, err
	}
	src = &clipped{Raster: raster}
	patch.Source = src
	res, err = db.Ingest(ctx, patch, opts)
	if err != nil {
		return nil, err
	}
	snapshot, ok := res.Snapshots[Zone]
	if !ok || len(res.Snapshots) != 1 || res.Chunks[Zone] != 2 || res.Tag != Tag || res.Tagged != snapshot {
		return nil, fmt.Errorf("resumed ingest: %+v", res)
	}
	report.Snapshot = snapshot.String()
	report.Chunks = res.Chunks[Zone]
	report.ResumeMS = millis(start)
	report.ResumeOps = counts().since(beforeOps)

	start = time.Now()
	fills, puts := src.fills, counts().Puts
	res, err = db.Ingest(ctx, patch, opts)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(res.Skipped, opts.Zones) || len(res.Snapshots) != 0 || res.Tagged != snapshot ||
		src.fills != fills || counts().Puts != puts {
		return nil, fmt.Errorf("repeat ingest wrote or re-read: %+v, fills %d -> %d, puts %d -> %d", res, fills, src.fills, puts, counts().Puts)
	}
	report.RepeatMS = millis(start)
	return report, nil
}

type ReadReport struct {
	Snapshot        string  `json:"snapshot"`
	Valid           int     `json:"valid"`
	MaskDifferences int     `json:"mask_differences"`
	Mean            float64 `json:"mean_m"`
	StdDev          float64 `json:"stddev_m"`
	MaxAbs          float64 `json:"max_abs_m"`
	ReadMS          float64 `json:"read_ms"`
}

// Read reads the immutable ingest tag's fixed window and checks the full
// validity mask and every populated value against the GDAL recording.
func Read(ctx context.Context, st storage.Storage, opts *icechunk.Options, reference []byte) (*ReadReport, error) {
	if got := fmt.Sprintf("%x", sha256.Sum256(reference)); got != referenceSHA {
		return nil, fmt.Errorf("%s SHA-256 %s, want %s", Reference, got, referenceSHA)
	}
	start := time.Now()
	r, err := utmdb.OpenReader(ctx, st, opts, icechunk.AtTag(Tag))
	if err != nil {
		return nil, err
	}
	layout := space.Layout{Zone: Zone, Level: space.M25}
	const x0, y1 = 608600, 7825550
	row, col, ok := layout.CellOf(x0+12.5, y1-12.5)
	if !ok || layout.XEdge(col) != x0 || layout.YEdge(row) != y1 {
		return nil, errors.New("the Kvalsund reference does not align with zone 34")
	}
	w := space.Window{Zone: Zone, Level: space.M25, Row: row, Col: col, Rows: 100, Cols: 100}
	piece, err := r.ReadWindow(ctx, "dem", w, nil)
	if err != nil {
		return nil, err
	}
	values := piece.Float64s()
	if len(reference) != len(values)*4 {
		return nil, errors.New("wrong GDAL reference size")
	}
	report := &ReadReport{Snapshot: r.SnapshotID().String()}
	var total, squares float64
	for i, got := range values {
		want := float64(math.Float32frombits(binary.LittleEndian.Uint32(reference[i*4:])))
		if math.IsInf(got, 0) || math.IsInf(want, 0) {
			return nil, fmt.Errorf("non-finite height at cell %d", i)
		}
		if math.IsNaN(got) != math.IsNaN(want) {
			report.MaskDifferences++
			continue
		}
		if !math.IsNaN(want) {
			d := got - want
			report.Valid++
			total += d
			squares += d * d
			report.MaxAbs = max(report.MaxAbs, math.Abs(d))
		}
	}
	if report.Valid != 10000 || report.MaskDifferences != 0 {
		return nil, fmt.Errorf("readback: %d valid cells, %d mask differences", report.Valid, report.MaskDifferences)
	}
	report.Mean = total / float64(report.Valid)
	report.StdDev = math.Sqrt(max(0, squares/float64(report.Valid)-report.Mean*report.Mean))
	if math.Abs(report.Mean) > 0.01 || report.StdDev > 0.05 {
		return nil, fmt.Errorf("readback: mean %g m, standard deviation %g m", report.Mean, report.StdDev)
	}
	report.ReadMS = millis(start)
	return report, nil
}
