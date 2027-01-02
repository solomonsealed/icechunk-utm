package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/icezarr"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/raster-go/overview"
	zarr "github.com/solomonsealed/zarr-go"
)

const layerName = "dem"

var levels = append([]space.Level{space.M25}, space.M25.Overviews()...)

type layerLayout struct {
	Name       string   `json:"name"`
	Native     string   `json:"native"`
	Vertical   string   `json:"vertical_datum"`
	ChunkCells uint64   `json:"spatial_chunk"`
	Zones      []string `json:"zones"`
	DataType   string   `json:"data_type"`
	Units      string   `json:"units"`
	Aggregate  string   `json:"aggregate"`
	Levels     []string `json:"levels"`
	PlanSHA    string   `json:"provenance_plan_sha256,omitempty"`
}

func attrInto(attrs map[string]any, key string, target any) error {
	v, ok := attrs[key]
	if !ok {
		return fmt.Errorf("missing %s attribute", key)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func inspectLayout(s *icechunk.Session) (layerLayout, error) {
	root, err := s.Attributes("/")
	if err != nil {
		return layerLayout{}, err
	}
	var grid struct {
		Version int     `json:"version"`
		Chunk   uint64  `json:"chunk"`
		Overlap float64 `json:"overlap_m"`
		Frame   string  `json:"frame"`
		Epoch   float64 `json:"epoch"`
	}
	if err := attrInto(root, "utm:grid", &grid); err != nil {
		return layerLayout{}, err
	}
	if grid.Version != space.GridVersion || grid.Chunk != space.ChunkCells || grid.Overlap != space.OverlapM || grid.Frame != space.FrameName || grid.Epoch != space.Epoch {
		return layerLayout{}, fmt.Errorf("unexpected UTM grid layout or frame")
	}
	attrs, err := s.Attributes("/layers/" + layerName)
	if err != nil {
		return layerLayout{}, err
	}
	var l struct {
		Name       string   `json:"name"`
		Native     string   `json:"native"`
		Vertical   string   `json:"vertical_datum"`
		ChunkCells uint64   `json:"spatial_chunk"`
		Zones      []string `json:"zones"`
		Dims       []any    `json:"dims"`
		Variables  []struct {
			Name, Units, Aggregate string
			DataType               string `json:"data_type"`
		} `json:"variables"`
		Provenance struct {
			PlanSHA string `json:"glo30_plan_sha256"`
		} `json:"provenance"`
	}
	if err := attrInto(attrs, "utm:layer", &l); err != nil {
		return layerLayout{}, err
	}
	if l.Name != layerName || l.Native != space.M25.String() || l.Vertical != "EGM2008" || len(l.Dims) != 0 || len(l.Variables) != 1 ||
		(l.ChunkCells != 1000 && l.ChunkCells != 500 && l.ChunkCells != 250) {
		return layerLayout{}, fmt.Errorf("unexpected GLO-30 DEM layer layout")
	}
	v := l.Variables[0]
	if v.Name != layerName || v.DataType != "float32" || v.Units != "m" || v.Aggregate != "mean" {
		return layerLayout{}, fmt.Errorf("expected a float32 metre DEM with mean overviews")
	}
	out := layerLayout{Name: l.Name, Native: l.Native, Vertical: l.Vertical, ChunkCells: l.ChunkCells,
		DataType: v.DataType, Units: v.Units, Aggregate: v.Aggregate, PlanSHA: l.Provenance.PlanSHA}
	if l.Zones == nil {
		for _, z := range space.Zones() {
			out.Zones = append(out.Zones, z.String())
		}
	} else {
		if len(l.Zones) == 0 {
			return layerLayout{}, fmt.Errorf("DEM declares no zones")
		}
		for _, name := range l.Zones {
			z, err := space.ParseZone(name)
			if err != nil || z.String() != name || slices.Contains(out.Zones, name) {
				return layerLayout{}, fmt.Errorf("invalid or duplicate declared zone %q", name)
			}
			out.Zones = append(out.Zones, name)
		}
		slices.Sort(out.Zones)
	}
	for _, lv := range levels {
		out.Levels = append(out.Levels, lv.String())
	}
	return out, nil
}

type chunkStats struct {
	StoredChunks uint64 `json:"stored_chunks"`
	NativeChunks uint64 `json:"native_chunks"`
	InlineChunks uint64 `json:"inline_chunks"`
	EncodedBytes uint64 `json:"encoded_bytes"`
	NativeBytes  uint64 `json:"native_encoded_bytes"`
	InlineBytes  uint64 `json:"inline_encoded_bytes"`
}

func (s *chunkStats) add(other chunkStats) error {
	s.StoredChunks += other.StoredChunks
	s.NativeChunks += other.NativeChunks
	s.InlineChunks += other.InlineChunks
	if err := addBytes(&s.EncodedBytes, other.EncodedBytes); err != nil {
		return err
	}
	if err := addBytes(&s.NativeBytes, other.NativeBytes); err != nil {
		return err
	}
	return addBytes(&s.InlineBytes, other.InlineBytes)
}

type levelStats struct {
	Level         string `json:"level"`
	ManifestRefs  uint64 `json:"manifest_refs"`
	ManifestBytes uint64 `json:"referenced_manifest_bytes"`
	chunkStats
	sampleCoord uint64
}

type ingestState struct {
	Lock     string   `json:"lock"`
	Variable string   `json:"variable"`
	At       []uint64 `json:"at"`
	Chunks   uint64   `json:"chunks"`
}

type zoneState struct {
	Source string `json:"source"`
	ingestState
}

type zoneReport struct {
	Zone     string       `json:"zone"`
	Declared bool         `json:"declared"`
	Ingest   *zoneState   `json:"ingest,omitempty"`
	Levels   []levelStats `json:"levels"`
}

type snapshotReport struct {
	ID                  string       `json:"snapshot"`
	SpecVersion         int          `json:"spec_version"`
	Zones               []zoneReport `json:"zones"`
	ManifestObjects     objectStats  `json:"unique_manifest_objects"`
	NativeObjects       objectStats  `json:"unique_native_chunk_objects"`
	Chunks              chunkStats   `json:"chunks"`
	EmptyNativeZones    []string     `json:"empty_native_zones"`
	MissingIngestStates []string     `json:"missing_ingest_states"`
	nativeNodes         map[string]*icechunk.Node
}

func nodePath(zone space.Zone, level space.Level) string {
	return fmt.Sprintf("/%s/%s/%s/%s", zone, layerName, level, layerName)
}

func validateArray(n *icechunk.Node, zone space.Zone, lv space.Level, size uint64) error {
	if n.Type != icechunk.ArrayNode || n.Array == nil {
		return fmt.Errorf("expected array at %s", n.Path)
	}
	m, err := zarr.ParseMetadata(n.ZarrMetadata)
	if err != nil {
		return err
	}
	layout := space.Layout{Zone: zone, Level: lv}
	rows, cols := layout.Shape()
	if m.ZarrFormat != 3 || m.RepairPending() || m.DataType.String() != "float32" ||
		!slices.Equal(m.Shape, []uint64{rows, cols}) || !slices.Equal(m.ChunkShape, []uint64{size, size}) ||
		len(m.DimensionNames) != 2 || m.DimensionNames[0] == nil || m.DimensionNames[1] == nil || *m.DimensionNames[0] != "y" || *m.DimensionNames[1] != "x" {
		return fmt.Errorf("unexpected Zarr array layout at %s", n.Path)
	}
	fill, err := m.FillValueArray().Float64s()
	if err != nil || len(fill) != 1 || !math.IsNaN(fill[0]) {
		return fmt.Errorf("expected NaN fill at %s", n.Path)
	}
	if len(n.Array.Shape) != 2 || !slices.Equal(n.Array.DimensionNames, []string{"y", "x"}) {
		return fmt.Errorf("unexpected Icechunk array rank/dimensions at %s", n.Path)
	}
	for i, shape := range []uint64{rows, cols} {
		if n.Array.Shape[i].ArrayLength != shape || uint64(n.Array.Shape[i].NumChunks) != (shape+size-1)/size {
			return fmt.Errorf("the Icechunk grid differs from the Zarr layout at %s", n.Path)
		}
	}
	var transform []float64
	if err := attrInto(m.Attributes, "spatial:transform", &transform); err != nil {
		return err
	}
	t := layout.Transform()
	if !slices.Equal(transform, t[:]) || m.Attributes["proj:code"] != fmt.Sprintf("EPSG:%d", zone.EPSG()) || m.Attributes["units"] != "m" || m.Attributes["spatial:registration"] != "pixel" {
		return fmt.Errorf("unexpected georeferencing at %s", n.Path)
	}
	return nil
}

func coordKey(row, col uint32) uint64 { return uint64(row)<<32 | uint64(col) }

func inspectArray(ctx context.Context, s *icechunk.Session, n *icechunk.Node, lv space.Level, files map[icechunk.ManifestID]icechunk.ManifestFileInfo,
	owners map[icechunk.ManifestID]int, disk *inventory, nativeSeen map[icechunk.ChunkID]bool, nativeObjects *objectStats) (levelStats, map[uint64]bool, error) {
	stats := levelStats{Level: lv.String()}
	coords := map[uint64]bool{}
	seen := map[icechunk.ManifestID]bool{}
	var expected uint64
	shared := false
	for _, mr := range n.Array.Manifests {
		f, ok := files[mr.ID]
		if !ok || seen[mr.ID] {
			return stats, nil, fmt.Errorf("missing or duplicate manifest reference at %s", n.Path)
		}
		seen[mr.ID] = true
		if len(mr.Extents) != 0 && len(mr.Extents) != 2 {
			return stats, nil, fmt.Errorf("invalid manifest extent rank at %s", n.Path)
		}
		for i, span := range mr.Extents {
			if span.From >= span.To || span.To > n.Array.Shape[i].NumChunks {
				return stats, nil, fmt.Errorf("invalid manifest extent at %s", n.Path)
			}
		}
		stats.ManifestRefs++
		if err := addBytes(&stats.ManifestBytes, f.SizeBytes); err != nil {
			return stats, nil, err
		}
		expected += uint64(f.NumChunkRefs)
		shared = shared || owners[mr.ID] > 1
	}
	for entry, err := range s.ChunkRefs(ctx, n.Path) {
		if err != nil {
			return stats, nil, err
		}
		if entry.Ref == nil || len(entry.Coords) != 2 || entry.Coords[0] >= n.Array.Shape[0].NumChunks || entry.Coords[1] >= n.Array.Shape[1].NumChunks {
			return stats, nil, fmt.Errorf("malformed chunk coordinates/ref at %s", n.Path)
		}
		k := coordKey(entry.Coords[0], entry.Coords[1])
		if coords[k] {
			return stats, nil, fmt.Errorf("duplicate chunk coordinates %v at %s", entry.Coords, n.Path)
		}
		coords[k] = true
		ref := entry.Ref
		size := ref.Size()
		if size == 0 {
			return stats, nil, fmt.Errorf("empty encoded chunk at %s %v", n.Path, entry.Coords)
		}
		stats.StoredChunks++
		if err := addBytes(&stats.EncodedBytes, size); err != nil {
			return stats, nil, err
		}
		switch ref.Kind {
		case icechunk.InlineChunk:
			stats.InlineChunks++
			if err := addBytes(&stats.InlineBytes, size); err != nil {
				return stats, nil, err
			}
		case icechunk.NativeChunk:
			if ref.ID == (icechunk.ChunkID{}) {
				return stats, nil, fmt.Errorf("zero native object ID at %s", n.Path)
			}
			objectSize, err := disk.require("chunks/" + ref.ID.String())
			if err != nil {
				return stats, nil, err
			}
			if ref.Offset > objectSize || ref.Length > objectSize-ref.Offset {
				return stats, nil, fmt.Errorf("native chunk range outside object %s", ref.ID)
			}
			stats.NativeChunks++
			if err := addBytes(&stats.NativeBytes, size); err != nil {
				return stats, nil, err
			}
			if !nativeSeen[ref.ID] {
				nativeSeen[ref.ID] = true
				if err := nativeObjects.add(objectSize); err != nil {
					return stats, nil, err
				}
			}
		default:
			return stats, nil, fmt.Errorf("nonlocal chunk reference %s at %s", ref.Kind, n.Path)
		}
	}
	// ChunkRefs filters references outside the array/manifest extents.
	// Reconcile the snapshot's recorded counts so an omitted malformed ref
	// cannot silently disappear from the report. Shared manifests are
	// reconciled once across the entire snapshot below.
	if !shared && stats.StoredChunks != expected {
		return stats, nil, fmt.Errorf("manifest chunk count differs at %s: %d refs, expected %d", n.Path, stats.StoredChunks, expected)
	}
	if len(coords) != 0 {
		keys := slices.Sorted(maps.Keys(coords))
		stats.sampleCoord = keys[len(keys)/2]
	}
	return stats, coords, nil
}

// hasOverview reports whether the stored chunks of an array give any overview
// cell a value. A mean needs half of its block (SPEC.md, rule 5), so chunks
// with little data may give none, and then the overview chunk above them isn't
// stored either.
func hasOverview(ctx context.Context, s *icechunk.Session, path string, chunks []uint64, factor int) (bool, error) {
	a, err := icezarr.OpenArray(ctx, s, path, nil)
	if err != nil {
		return false, err
	}
	shape, size := a.Shape(), a.Chunks()
	for _, key := range chunks {
		row, col := uint64(uint32(key>>32))*size[0], uint64(uint32(key))*size[1]
		rows, cols := min(size[0], shape[0]-row), min(size[1], shape[1]-col)
		chunk, err := a.Read(ctx, []uint64{row, col}, []uint64{rows, cols})
		if err != nil {
			return false, err
		}
		cells, err := chunk.Float64s()
		if err != nil {
			return false, err
		}
		means := make([]float64, int(rows)/factor*(int(cols)/factor))
		overview.Mean(cells, int(rows), int(cols), factor, means)
		if slices.ContainsFunc(means, func(v float64) bool { return !math.IsNaN(v) }) {
			return true, nil
		}
	}
	return false, nil
}

func scanSnapshot(ctx context.Context, s *icechunk.Session, layout layerLayout, disk *inventory, complete bool) (snapshotReport, error) {
	snap := s.Snapshot()
	out := snapshotReport{ID: snap.ID().String(), SpecVersion: snap.SpecVersion(), nativeNodes: map[string]*icechunk.Node{}}
	if _, err := disk.require("snapshots/" + out.ID); err != nil {
		return out, err
	}
	all, err := s.Nodes()
	if err != nil {
		return out, err
	}
	nodes := make(map[string]*icechunk.Node, len(all))
	ids := map[icechunk.NodeID]bool{}
	for _, n := range all {
		if nodes[n.Path] != nil || ids[n.ID] {
			return out, fmt.Errorf("duplicate node path or ID at %s", n.Path)
		}
		nodes[n.Path], ids[n.ID] = n, true
	}
	want := map[string]icechunk.NodeType{"/": icechunk.GroupNode, "/layers": icechunk.GroupNode, "/layers/" + layerName: icechunk.GroupNode}
	for _, z := range space.Zones() {
		root := "/" + z.String()
		want[root] = icechunk.GroupNode
		if !slices.Contains(layout.Zones, z.String()) {
			continue
		}
		want[root+"/"+layerName] = icechunk.GroupNode
		for _, lv := range levels {
			want[root+"/"+layerName+"/"+lv.String()] = icechunk.GroupNode
			want[nodePath(z, lv)] = icechunk.ArrayNode
		}
	}
	for path, kind := range want {
		if n := nodes[path]; n == nil || n.Type != kind {
			return out, fmt.Errorf("missing or wrong-type expected node %s", path)
		}
	}
	for _, n := range all {
		if _, ok := want[n.Path]; !ok {
			return out, fmt.Errorf("unexpected node %s in dedicated DEM repository", n.Path)
		}
	}
	files, err := snap.ManifestFiles()
	if err != nil {
		return out, err
	}
	manifestInfo := map[icechunk.ManifestID]icechunk.ManifestFileInfo{}
	var expected uint64
	for _, f := range files {
		if _, exists := manifestInfo[f.ID]; exists || f.ID == (icechunk.ManifestID{}) || f.NumChunkRefs == 0 {
			return out, fmt.Errorf("duplicate or empty manifest file %s", f.ID)
		}
		size, err := disk.require("manifests/" + f.ID.String())
		if err != nil || size != f.SizeBytes {
			return out, fmt.Errorf("manifest %s file size differs from snapshot: %v", f.ID, err)
		}
		manifestInfo[f.ID] = f
		expected += uint64(f.NumChunkRefs)
		if err := out.ManifestObjects.add(size); err != nil {
			return out, err
		}
	}
	owners := map[icechunk.ManifestID]int{}
	for _, n := range all {
		if n.Array != nil {
			for _, mr := range n.Array.Manifests {
				owners[mr.ID]++
			}
		}
	}
	for id := range manifestInfo {
		if owners[id] == 0 {
			return out, fmt.Errorf("unreferenced manifest table entry %s", id)
		}
	}
	nativeSeen := map[icechunk.ChunkID]bool{}
	for _, z := range space.Zones() {
		zr := zoneReport{Zone: z.String(), Declared: slices.Contains(layout.Zones, z.String()), Levels: []levelStats{}}
		if zr.Declared {
			attrs, err := s.Attributes("/" + z.String() + "/" + layerName)
			if err != nil {
				return out, err
			}
			if _, ok := attrs["utm:ingest"]; ok {
				var states map[string]ingestState
				if err := attrInto(attrs, "utm:ingest", &states); err != nil || len(states) > 1 {
					return out, fmt.Errorf("invalid ingest state in zone %s: %v", z, err)
				}
				for source, state := range states {
					zr.Ingest = &zoneState{Source: source, ingestState: state}
				}
			}
			var prior map[uint64]bool
			for i, lv := range levels {
				n := nodes[nodePath(z, lv)]
				if err := validateArray(n, z, lv, layout.ChunkCells); err != nil {
					return out, err
				}
				stats, coords, err := inspectArray(ctx, s, n, lv, manifestInfo, owners, disk, nativeSeen, &out.NativeObjects)
				if err != nil {
					return out, fmt.Errorf("%s: %w", n.Path, err)
				}
				if i == 0 {
					out.nativeNodes[n.Path] = n
					if stats.StoredChunks == 0 {
						out.EmptyNativeZones = append(out.EmptyNativeZones, z.String())
					}
					if zr.Ingest == nil {
						out.MissingIngestStates = append(out.MissingIngestStates, z.String())
						if stats.StoredChunks != 0 {
							return out, fmt.Errorf("populated zone %s has no ingest lock state", z)
						}
					} else if zr.Ingest.Variable != layerName || len(zr.Ingest.At) != 0 || zr.Ingest.Chunks != stats.StoredChunks {
						return out, fmt.Errorf("native count or variable disagrees with ingest state in zone %s", z)
					}
				} else {
					factor := uint32(lv / levels[i-1])
					// The stored chunks of the finer level, by the overview chunk above them.
					below := map[uint64][]uint64{}
					for key := range prior {
						parent := coordKey(uint32(key>>32)/factor, uint32(key)/factor)
						below[parent] = append(below[parent], key)
					}
					for key := range coords {
						if below[key] == nil {
							return out, fmt.Errorf("overview chunk outside populated parent coverage at %s", n.Path)
						}
					}
					for key, fine := range below {
						if !complete || coords[key] {
							continue
						}
						missing, err := hasOverview(ctx, s, nodePath(z, levels[i-1]), fine, int(factor))
						if err != nil {
							return out, err
						}
						if missing {
							return out, fmt.Errorf("incomplete overview chunk coverage at %s", n.Path)
						}
					}
				}
				prior = coords
				zr.Levels = append(zr.Levels, stats)
				if err := out.Chunks.add(stats.chunkStats); err != nil {
					return out, err
				}
			}
		}
		out.Zones = append(out.Zones, zr)
	}
	if out.Chunks.StoredChunks != expected {
		return out, fmt.Errorf("snapshot manifest reference total %d differs from enumerated %d", expected, out.Chunks.StoredChunks)
	}
	return out, nil
}
