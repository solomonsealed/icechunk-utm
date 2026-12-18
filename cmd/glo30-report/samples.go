package main

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/space"
)

// A small deterministic sample of the actual stored objects at the final
// snapshot. This measures the reader (including decompression), not source
// agreement or cold-disk throughput.
type readSample struct {
	Zone         string   `json:"zone"`
	Level        string   `json:"level"`
	Row          uint64   `json:"row"`
	Col          uint64   `json:"col"`
	Rows         uint64   `json:"rows"`
	Cols         uint64   `json:"cols"`
	Snapshot     string   `json:"snapshot"`
	FirstOpenMS  float64  `json:"reader_open_ms"`
	FirstReadMS  float64  `json:"first_read_ms"`
	RepeatReadMS float64  `json:"repeat_read_ms"`
	ValidCells   int      `json:"valid_cells"`
	Min          *float64 `json:"min_m,omitempty"`
	Max          *float64 `json:"max_m,omitempty"`
	StoredSHA256 string   `json:"stored_window_sha256"`
}

func elapsedMS(start time.Time) float64 {
	return float64(time.Since(start)) / float64(time.Millisecond)
}

func sampleReads(ctx context.Context, st storage.Storage, opts *icechunk.Options, id icechunk.SnapshotID, layout layerLayout, snapshot snapshotReport) ([]readSample, error) {
	// Include west/central/east UTM and both UPS caps, if populated. Use one
	// existing median chunk per level and a 16x16 window near its centre.
	var zones []zoneReport
	preferred := []string{"01", "31", "60", "upsn", "upss"}
	for _, z := range snapshot.Zones {
		if slices.Contains(preferred, z.Zone) && z.Declared && z.Levels[0].StoredChunks != 0 {
			zones = append(zones, z)
		}
	}
	for _, z := range snapshot.Zones {
		if len(zones) == len(preferred) {
			break
		}
		if !slices.Contains(preferred, z.Zone) && z.Declared && z.Levels[0].StoredChunks != 0 {
			zones = append(zones, z)
		}
	}
	slices.SortFunc(zones, func(a, b zoneReport) int { return strings.Compare(a.Zone, b.Zone) })
	out := []readSample{}
	for _, z := range zones {
		zone, _ := space.ParseZone(z.Zone)
		for i, stat := range z.Levels {
			if stat.StoredChunks == 0 {
				continue
			}
			lv := levels[i]
			w := space.Window{Zone: zone, Level: lv, Row: uint64(uint32(stat.sampleCoord>>32)) * layout.ChunkCells,
				Col: uint64(uint32(stat.sampleCoord)) * layout.ChunkCells, Rows: 1, Cols: 1}.Chunk(layout.ChunkCells)
			rows, cols := min(w.Rows, 16), min(w.Cols, 16)
			w.Row, w.Col = w.Row+(w.Rows-rows)/2, w.Col+(w.Cols-cols)/2
			w.Rows, w.Cols = rows, cols
			start := time.Now()
			r, err := utmdb.OpenReader(ctx, st, opts, icechunk.AtSnapshot(id))
			if err != nil || r.SnapshotID() != id {
				return nil, fmt.Errorf("open pinned reader: %v", err)
			}
			sample := readSample{Zone: z.Zone, Level: lv.String(), Row: w.Row, Col: w.Col, Rows: w.Rows, Cols: w.Cols,
				Snapshot: id.String(), FirstOpenMS: elapsedMS(start)}
			start = time.Now()
			a, err := r.ReadWindow(ctx, layerName, w, nil)
			sample.FirstReadMS = elapsedMS(start)
			if err != nil {
				return nil, err
			}
			start = time.Now()
			b, err := r.ReadWindow(ctx, layerName, w, nil)
			sample.RepeatReadMS = elapsedMS(start)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(a.Values.Data, b.Values.Data) {
				return nil, fmt.Errorf("repeated pinned read changed in %s/%s", z.Zone, lv)
			}
			sample.StoredSHA256 = sha(a.Values.Data)
			lo, hi := math.Inf(1), math.Inf(-1)
			for _, v := range a.Float64s() {
				if math.IsNaN(v) {
					continue
				}
				if math.IsInf(v, 0) {
					return nil, fmt.Errorf("nonfinite height in %s/%s sample", z.Zone, lv)
				}
				sample.ValidCells++
				lo, hi = min(lo, v), max(hi, v)
			}
			if sample.ValidCells > 0 {
				sample.Min, sample.Max = &lo, &hi
			}
			out = append(out, sample)
		}
	}
	return out, nil
}
