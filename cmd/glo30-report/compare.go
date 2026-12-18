package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source/glo30"
	"github.com/solomonsealed/icechunk-utm/space"
)

type sourceOptions struct {
	Catalog, Downloads, Tiles, ExpectedCatalog string
	VerifyBytes, RangeReads, RangeBytes        uint64
}

func (o sourceOptions) requested() bool {
	return o.Catalog != "" || o.Downloads != "" || o.Tiles != "" || o.VerifyBytes != 0 || o.RangeReads != 0 || o.RangeBytes != 0
}

func (o sourceOptions) validate() error {
	if o.Catalog == "" || o.Downloads == "" || o.Tiles == "" || o.VerifyBytes == 0 || o.RangeReads == 0 || o.RangeBytes == 0 {
		return fmt.Errorf("source comparison requires -catalog, -downloads, -tiles and all three positive source I/O caps")
	}
	return nil
}

type sourceSample struct {
	Zone         string  `json:"zone"`
	Level        string  `json:"level"`
	Row          uint64  `json:"row"`
	Col          uint64  `json:"col"`
	Rows         uint64  `json:"rows"`
	Cols         uint64  `json:"cols"`
	ValidCells   int     `json:"valid_cells"`
	InvalidCells int     `json:"invalid_cells"`
	MaxAbsError  float64 `json:"maximum_absolute_error_m"`
}

type sourceComparison struct {
	CatalogSHA    string         `json:"catalog_sha256"`
	DownloadsSHA  string         `json:"downloads_sha256"`
	VerifyByteCap uint64         `json:"verify_byte_cap"`
	RangeReadCap  uint64         `json:"range_read_cap"`
	RangeByteCap  uint64         `json:"range_byte_cap"`
	VerifiedTiles int            `json:"verified_tiles"`
	VerifiedBytes uint64         `json:"verified_bytes"`
	VerifyBytes   uint64         `json:"verify_bytes_reserved"`
	RangeReads    uint64         `json:"range_reads_reserved"`
	RangeBytes    uint64         `json:"range_bytes_reserved"`
	EmptyZones    []string       `json:"empty_zones"`
	Samples       []sourceSample `json:"samples"`
	ValidCells    int            `json:"valid_cells"`
	InvalidCells  int            `json:"invalid_cells"`
}

func localManifest(path string, size uint64) ([]byte, error) {
	if size == 0 || size > maxLockBytes {
		return nil, fmt.Errorf("locked manifest is empty or oversized")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || uint64(info.Size()) != size {
		return nil, fmt.Errorf("manifest %s has unexpected size or type", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || uint64(info.Size()) != size {
		return nil, fmt.Errorf("manifest %s has unexpected size or type", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(size)+1))
	if err != nil {
		return nil, err
	}
	if uint64(len(raw)) != size {
		return nil, fmt.Errorf("manifest %s changed while reading", path)
	}
	return raw, nil
}

func openComparisonSource(ctx context.Context, plan *fullPlanInfo, o sourceOptions) (*glo30.LocalRouter, error) {
	if err := o.validate(); err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, fmt.Errorf("source comparison requires a locked downloaded catalog plan")
	}
	if o.ExpectedCatalog != "" && plan.CatalogSHA != o.ExpectedCatalog {
		return nil, fmt.Errorf("locked catalog does not match -catalog-sha256")
	}
	raw, err := localManifest(o.Catalog, plan.CatalogBytes)
	if err != nil {
		return nil, err
	}
	catalog, err := glo30.ReadCatalog(bytes.NewReader(raw), plan.CatalogSHA)
	if err != nil {
		return nil, err
	}
	raw, err = localManifest(o.Downloads, plan.DownloadsBytes)
	if err != nil {
		return nil, err
	}
	downloads, err := glo30.ReadDownloads(bytes.NewReader(raw), plan.DownloadsSHA, catalog)
	if err != nil {
		return nil, err
	}
	if downloads.Len() != plan.Tiles || downloads.SourceBytes() != plan.SourceBytes {
		return nil, fmt.Errorf("catalog identity disagrees with locked source count or bytes")
	}
	// Serial leases with bounded descriptors and the existing sampler's tile
	// subdivision. Verify/range counters reserve actual I/O before any read.
	return glo30.NewLocalRouter(ctx, catalog, downloads, o.Tiles, &glo30.LocalOptions{MaxWindows: 1, CacheTiles: 32, MaxOpenFiles: 4, MaxTilesPerWindow: 512, MaxVerifyBytes: o.VerifyBytes, MaxRangeReads: o.RangeReads, MaxRangeBytes: o.RangeBytes})
}

// Pick a 16x16 window containing a stored finite cell even when the median
// chunk's centre is nodata. At most one complete native chunk is decoded
// per populated zone; this selection never scans other chunk payloads.
func populatedSample(ctx context.Context, r *utmdb.Reader, zone space.Zone, stat levelStats, chunkCells uint64) (space.Window, []float64, error) {
	chunk := space.Window{Zone: zone, Level: space.M25, Row: uint64(uint32(stat.sampleCoord>>32)) * chunkCells, Col: uint64(uint32(stat.sampleCoord)) * chunkCells, Rows: 1, Cols: 1}.Chunk(chunkCells)
	piece, err := r.ReadWindow(ctx, layerName, chunk, nil)
	if err != nil {
		return space.Window{}, nil, err
	}
	values := piece.Float64s()
	if len(values) != chunk.Len() {
		return space.Window{}, nil, fmt.Errorf("unexpected native chunk cell count")
	}
	best, dist := -1, math.Inf(1)
	for i, value := range values {
		if math.IsNaN(value) {
			continue
		}
		if math.IsInf(value, 0) {
			return space.Window{}, nil, fmt.Errorf("nonfinite native elevation in sampled chunk %s", zone)
		}
		row, col := i/int(chunk.Cols), i%int(chunk.Cols)
		distance := math.Abs(float64(row)-float64(chunk.Rows)/2) + math.Abs(float64(col)-float64(chunk.Cols)/2)
		if distance < dist {
			best, dist = i, distance
		}
	}
	if best < 0 {
		return space.Window{}, nil, fmt.Errorf("stored sample chunk %s contains no valid elevations", zone)
	}
	row, col := uint64(best)/chunk.Cols, uint64(best)%chunk.Cols
	rows, cols := min(chunk.Rows, 16), min(chunk.Cols, 16)
	row = min(row-min(row, rows/2), chunk.Rows-rows)
	col = min(col-min(col, cols/2), chunk.Cols-cols)
	w := space.Window{Zone: zone, Level: space.M25, Row: chunk.Row + row, Col: chunk.Col + col, Rows: rows, Cols: cols}
	subset := make([]float64, w.Len())
	for y := range rows {
		first := (row+y)*chunk.Cols + col
		copy(subset[y*cols:(y+1)*cols], values[first:first+cols])
	}
	return w, subset, nil
}

func compareWindow(ctx context.Context, src utmdb.Source, w space.Window, actual []float64) (sourceSample, error) {
	out := sourceSample{Zone: w.Zone.String(), Level: w.Level.String(), Row: w.Row, Col: w.Col, Rows: w.Rows, Cols: w.Cols}
	if len(actual) != w.Len() {
		return out, fmt.Errorf("sample cell count mismatch")
	}
	expected, valid := make([]float64, w.Len()), make([]bool, w.Len())
	if err := src.Fill(ctx, w, expected, valid); err != nil {
		return out, err
	}
	grid := w.Grid()
	for i, value := range actual {
		x, y := grid.Centre(i/int(w.Cols), i%int(w.Cols))
		lon, lat, err := grid.CRS.Inverse(x, y)
		if err != nil {
			return out, err
		}
		sourceValid := valid[i] && w.Zone.Holds(lon, lat) && !math.IsNaN(expected[i])
		storedValid := !math.IsNaN(value)
		if sourceValid != storedValid {
			return out, fmt.Errorf("source validity differs in zone %s row %d col %d: source %v, stored %v", w.Zone, w.Row+uint64(i)/w.Cols, w.Col+uint64(i)%w.Cols, sourceValid, storedValid)
		}
		if !sourceValid {
			out.InvalidCells++
			continue
		}
		want := float32(expected[i])
		if math.IsInf(value, 0) || math.IsInf(float64(want), 0) || math.Float32bits(want) != math.Float32bits(float32(value)) {
			return out, fmt.Errorf("source float32 elevation differs in zone %s row %d col %d: source %.9g, stored %.9g", w.Zone, w.Row+uint64(i)/w.Cols, w.Col+uint64(i)%w.Cols, want, value)
		}
		out.ValidCells++
		out.MaxAbsError = max(out.MaxAbsError, math.Abs(value-float64(want)))
	}
	return out, nil
}

func compareSources(ctx context.Context, st storage.Storage, opts *icechunk.Options, id icechunk.SnapshotID, r *report, o sourceOptions) (*sourceComparison, error) {
	src, err := openComparisonSource(ctx, r.Lock.FullCatalog, o)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	reader, err := utmdb.OpenReader(ctx, st, opts, icechunk.AtSnapshot(id))
	if err != nil {
		return nil, err
	}
	result := &sourceComparison{CatalogSHA: r.Lock.FullCatalog.CatalogSHA, DownloadsSHA: r.Lock.FullCatalog.DownloadsSHA, VerifyByteCap: o.VerifyBytes, RangeReadCap: o.RangeReads, RangeByteCap: o.RangeBytes, EmptyZones: []string{}, Samples: []sourceSample{}}
	for _, zone := range r.Final.Zones {
		if !zone.Declared || zone.Levels[0].StoredChunks == 0 {
			result.EmptyZones = append(result.EmptyZones, zone.Zone)
			continue
		}
		z, err := space.ParseZone(zone.Zone)
		if err != nil {
			return nil, err
		}
		w, actual, err := populatedSample(ctx, reader, z, zone.Levels[0], r.Layout.ChunkCells)
		if err != nil {
			return nil, err
		}
		sample, err := compareWindow(ctx, src, w, actual)
		if err != nil {
			return nil, err
		}
		result.ValidCells += sample.ValidCells
		result.InvalidCells += sample.InvalidCells
		result.Samples = append(result.Samples, sample)
	}
	if len(result.Samples) == 0 {
		return nil, fmt.Errorf("there are no populated native chunks to compare")
	}
	stats := src.Stats()
	result.VerifiedTiles, result.VerifiedBytes, result.VerifyBytes = stats.VerifiedTiles, stats.VerifiedBytes, stats.VerifyBytes
	result.RangeReads, result.RangeBytes = stats.RangeReads, stats.RangeBytes
	return result, nil
}
