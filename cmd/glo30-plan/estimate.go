package main

import (
	"fmt"
	"math"
	"math/bits"

	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/space"
)

// Match DefaultSplitting's 64 x 64 spatial chunk partitions.
const manifestSide = 64
const native = space.M25
const bytesPerCell = 4

// Illustrative reference-only sizing from DefaultSplitting's ~80 KB per
// 4,096 references. Actual encoded and compressed manifests vary.
const scenarioBytesPerReference = 20

// A dense bitset is small even at 250 cells/chunk: a zone has fewer than
// half a million native chunk positions. It unions overlapping tile boxes
// without storing a map entry for each candidate.
type chunkSet struct {
	rows, cols uint64
	words      []uint64
}

func newSet(rows, cols uint64) chunkSet {
	return chunkSet{rows: rows, cols: cols, words: make([]uint64, divideUp(rows*cols, 64))}
}

func divideUp(n, d uint64) uint64 {
	return (n + d - 1) / d
}

func forLayout(z space.Zone, lv space.Level, size uint64) chunkSet {
	rows, cols := (space.Layout{Zone: z, Level: lv}).Shape()
	return newSet(divideUp(rows, size), divideUp(cols, size))
}

func (s chunkSet) set(row, col uint64) {
	if row >= s.rows || col >= s.cols {
		panic(fmt.Sprintf("chunk outside candidate grid: (%d,%d) of (%d,%d)", row, col, s.rows, s.cols))
	}
	i := row*s.cols + col
	s.words[i/64] |= 1 << (i % 64)
}

func (s chunkSet) add(w space.Window, size uint64) {
	for p := range w.Chunks(size) {
		s.set(p.Row/size, p.Col/size)
	}
}

func (s chunkSet) count() uint64 {
	var n uint64
	for _, word := range s.words {
		n += uint64(bits.OnesCount64(word))
	}
	return n
}

func (s chunkSet) outside(other chunkSet) uint64 {
	var n uint64
	for i, word := range s.words {
		n += uint64(bits.OnesCount64(word &^ other.words[i]))
	}
	return n
}

func (s chunkSet) each(f func(uint64, uint64)) {
	for page, word := range s.words {
		for word != 0 {
			i := uint64(page)*64 + uint64(bits.TrailingZeros64(word))
			f(i/s.cols, i%s.cols)
			word &= word - 1
		}
	}
}

// Parent indices follow rebuildLevel: the same chunk size in cells at both
// levels, with each fine chunk mapping into one coarser chunk.
func (s chunkSet) parent(z space.Zone, lv space.Level, size, factor uint64) chunkSet {
	p := forLayout(z, lv, size)
	s.each(func(r, c uint64) { p.set(r/factor, c/factor) })
	return p
}

func (s chunkSet) manifests() uint64 {
	p := newSet(divideUp(s.rows, manifestSide), divideUp(s.cols, manifestSide))
	s.each(func(r, c uint64) { p.set(r/manifestSide, c/manifestSide) })
	return p.count()
}

type zoneSource struct {
	Zone      string `json:"zone"`
	Tiles     uint64 `json:"tiles"`
	TileBytes uint64 `json:"tile_bytes"`
}

type levelReport struct {
	Level                          string `json:"level"`
	CandidateChunks                uint64 `json:"candidate_chunks"`
	GridChunkPositions             uint64 `json:"grid_chunk_positions"`
	PrimaryChunks                  uint64 `json:"primary_chunks"`
	OverlapOnlyChunks              uint64 `json:"overlap_only_chunks"`
	ManifestPartitions             uint64 `json:"manifest_partitions"`
	ManifestReferenceScenarioBytes uint64 `json:"manifest_reference_scenario_bytes"`
	RawFullChunkBytes              uint64 `json:"raw_full_chunk_bytes"`
}

func (l *levelReport) add(m levelReport) {
	l.CandidateChunks += m.CandidateChunks
	l.GridChunkPositions += m.GridChunkPositions
	l.PrimaryChunks += m.PrimaryChunks
	l.OverlapOnlyChunks += m.OverlapOnlyChunks
	l.ManifestPartitions += m.ManifestPartitions
	l.ManifestReferenceScenarioBytes += m.ManifestReferenceScenarioBytes
	l.RawFullChunkBytes += m.RawFullChunkBytes
}

type zoneReport struct {
	Zone   string        `json:"zone"`
	Levels []levelReport `json:"levels"`
}

type layoutReport struct {
	ChunkCells     uint64        `json:"chunk_cells"`
	FullChunkBytes uint64        `json:"full_chunk_bytes"`
	Totals         []levelReport `json:"totals_by_level"`
	AllLevels      levelReport   `json:"all_levels"`
	Zones          []zoneReport  `json:"zones"`
}

type report struct {
	Bucket                                 string         `json:"bucket"`
	CatalogSHA256                          string         `json:"catalog_sha256"`
	TileCount                              int            `json:"tile_count"`
	SourceBytes                            uint64         `json:"source_bytes"`
	SourceBytesByZoneSum                   uint64         `json:"source_bytes_by_zone_sum"`
	GridVersion                            int            `json:"grid_version"`
	NativeLevel                            string         `json:"native_level"`
	OverlapMetres                          float64        `json:"overlap_metres"`
	ManifestPartitionSide                  int            `json:"manifest_partition_side_chunks"`
	BytesPerCell                           int            `json:"bytes_per_cell"`
	ManifestReferenceScenarioBytesPerChunk int            `json:"manifest_reference_scenario_bytes_per_chunk"`
	ZoneSources                            []zoneSource   `json:"zone_sources"`
	Layouts                                []layoutReport `json:"layouts"`
}

type geometry struct {
	size    uint64
	cover   [63]chunkSet
	primary [63]chunkSet
}

func estimate(c glo30catalog.Catalog, sizes []uint64) (report, error) {
	out := report{Bucket: glo30catalog.Bucket, CatalogSHA256: c.SHA256, TileCount: len(c.Tiles), SourceBytes: c.Bytes,
		GridVersion: space.GridVersion, NativeLevel: native.String(), OverlapMetres: space.OverlapM,
		ManifestPartitionSide: manifestSide, BytesPerCell: bytesPerCell, ManifestReferenceScenarioBytesPerChunk: scenarioBytesPerReference}
	zones := space.Zones()
	sources := make([]zoneSource, len(zones))
	grids := make([]geometry, len(sizes))
	for i, z := range zones {
		sources[i].Zone = z.String()
	}
	for i, size := range sizes {
		if size != space.ChunkCells && size != 500 && size != 250 {
			return report{}, fmt.Errorf("invalid chunk size %d", size)
		}
		g := &grids[i]
		g.size = size
		for _, z := range zones {
			g.cover[z] = forLayout(z, native, size)
			g.primary[z] = forLayout(z, native, size)
		}
	}
	for _, t := range c.Tiles {
		cover := space.Cover(t.Box(), native)
		primary := space.Primary(t.Box(), native)
		if len(cover) == 0 {
			return report{}, fmt.Errorf("no grid coverage for %s", t.Key)
		}
		for _, w := range cover {
			s := &sources[int(w.Zone)-1]
			s.Tiles++
			s.TileBytes += t.Size
			for i := range grids {
				grids[i].cover[w.Zone].add(w, grids[i].size)
			}
		}
		for _, w := range primary {
			for i := range grids {
				grids[i].primary[w.Zone].add(w, grids[i].size)
			}
		}
	}
	for _, s := range sources {
		if s.TileBytes > math.MaxUint64-out.SourceBytesByZoneSum {
			return report{}, fmt.Errorf("zone bytes overflow")
		}
		out.SourceBytesByZoneSum += s.TileBytes
	}
	out.ZoneSources = sources
	levels := append([]space.Level{native}, native.Overviews()...)
	for _, g := range grids {
		lr := layoutReport{ChunkCells: g.size, FullChunkBytes: g.size * g.size * bytesPerCell, Totals: make([]levelReport, len(levels))}
		lr.AllLevels.Level = "all"
		for i, lv := range levels {
			lr.Totals[i].Level = lv.String()
		}
		for _, z := range zones {
			zr := zoneReport{Zone: z.String()}
			cs, ps := g.cover[z], g.primary[z]
			for i, lv := range levels {
				if i > 0 {
					factor := uint64(lv / levels[i-1])
					cs = cs.parent(z, lv, g.size, factor)
					ps = ps.parent(z, lv, g.size, factor)
				}
				n := cs.count()
				l := levelReport{Level: lv.String(), CandidateChunks: n, GridChunkPositions: cs.rows * cs.cols, PrimaryChunks: ps.count(), OverlapOnlyChunks: cs.outside(ps),
					ManifestPartitions: cs.manifests(), ManifestReferenceScenarioBytes: n * scenarioBytesPerReference, RawFullChunkBytes: n * lr.FullChunkBytes}
				zr.Levels = append(zr.Levels, l)
				lr.Totals[i].add(l)
				lr.AllLevels.add(l)
			}
			lr.Zones = append(lr.Zones, zr)
		}
		out.Layouts = append(out.Layouts, lr)
	}
	return out, nil
}
