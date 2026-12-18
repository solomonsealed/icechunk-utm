package utmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/icezarr"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

// An Aggregate is how an overview cell is computed from the finer cells under it.
type Aggregate string

const (
	// Mean is the mean of the block, valid when at least half of it is.
	Mean Aggregate = "mean"
	// Mode is the block's commonest value, valid when at least half of it is.
	Mode Aggregate = "mode"
	// Sum is the block's total, for extensive quantities such as tonnes: means
	// of means net gains against losses. It is valid when any cell is.
	Sum Aggregate = "sum"
)

// A Dim is a dimension before (y, x), such as time or band.
type Dim struct {
	Name string `json:"name"`
	Size uint64 `json:"size"`
	// Chunk is its chunk length, 1 if zero.
	Chunk uint64 `json:"chunk,omitempty"`
}

// A Variable is one more array of a layer, on the layer's lattice.
type Variable struct {
	Name, DataType         string
	Fill                   any
	ScaleFactor, AddOffset float64
	Units, LongName        string
	Aggregate              Aggregate
}

// A Layer describes a global variable on the grid. CreateLayer makes every node
// it will use, so writers never create nodes or edit an array's metadata.
type Layer struct {
	// Name is path-safe: letters, digits, dot, dash and underscore.
	Name string
	// DataType is a real number type: int8 … int64, uint8 … uint64, float32
	// or float64.
	DataType string
	// Fill is the stored value meaning no data, of the type's Go type. Floats
	// default to NaN. Integers must give one.
	Fill any
	// ScaleFactor and AddOffset pack physical values, as CF defines them.
	ScaleFactor, AddOffset float64
	Units, LongName        string
	// Native is the finest level: the level sources are written at.
	Native space.Level
	// Aggregate is how overviews are computed, Mean if empty.
	Aggregate Aggregate
	// VerticalDatum, for heights, is the datum a source must declare.
	VerticalDatum string
	// Dims are dimensions before (y, x).
	Dims []Dim
	// SpatialChunk is the chunk side in cells: 1000 (if zero), 500 or 250.
	SpatialChunk uint64
	// Zones limits a sparse layer to some zones. A source with cells in any
	// other zone fails, so a patch by a zone edge must list both. Nil means
	// every zone, and an empty list is refused.
	Zones []space.Zone
	// Compressors replace the default, Blosc with zstd and byte shuffle.
	Compressors []zarr.CodecSpec
	// Extra are more arrays on the same lattice, such as a count beside a DEM.
	Extra []Variable
	// Provenance describes the layer: dataset, licence and so on. It is stored
	// once, on the layer's group.
	Provenance map[string]any
}

// maxChunkBytes is the most a chunk may hold raw: what the exporter's consumer
// has shown fits a 128 MiB Worker, one chunk at a time.
const maxChunkBytes = 8 << 20

var layerName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

const layerAttr = "utm:layer"

// layerInfo is a layer as stored on its group under /layers.
type layerInfo struct {
	Name         string         `json:"name"`
	Native       string         `json:"native"`
	Vertical     string         `json:"vertical_datum,omitempty"`
	Dims         []Dim          `json:"dims,omitempty"`
	SpatialChunk uint64         `json:"spatial_chunk"`
	Zones        []string       `json:"zones,omitempty"`
	Variables    []varInfo      `json:"variables"`
	Provenance   map[string]any `json:"provenance,omitempty"`

	native space.Level
	zones  []space.Zone
}

type varInfo struct {
	Name      string    `json:"name"`
	DataType  string    `json:"data_type"`
	Units     string    `json:"units,omitempty"`
	LongName  string    `json:"long_name,omitempty"`
	Aggregate Aggregate `json:"aggregate"`
}

func (l *layerInfo) levels() []space.Level {
	return append([]space.Level{l.native}, l.native.Overviews()...)
}

func (l *layerInfo) hasZone(z space.Zone) bool { return slices.Contains(l.zones, z) }

func (l *layerInfo) variable(name string) (*varInfo, error) {
	if name == "" {
		name = l.Name
	}
	for i := range l.Variables {
		if l.Variables[i].Name == name {
			return &l.Variables[i], nil
		}
	}
	return nil, fmt.Errorf("%w: variable %q of layer %q", ErrNoLayer, name, l.Name)
}

func (l *layerInfo) hasLevel(lv space.Level) bool { return slices.Contains(l.levels(), lv) }

// checkAt checks an index along the layer's dimensions before (y, x).
func (l *layerInfo) checkAt(at []uint64) error {
	if len(at) != len(l.Dims) {
		return fmt.Errorf("%w: layer %q has %d dimensions before (y, x), got index %v", ErrNoLayer, l.Name, len(l.Dims), at)
	}
	for i, d := range l.Dims {
		if at[i] >= d.Size {
			return fmt.Errorf("%w: index %d along %q of size %d", ErrNoLayer, at[i], d.Name, d.Size)
		}
	}
	return nil
}

func arrayPath(z space.Zone, layer string, lv space.Level, variable string) string {
	return fmt.Sprintf("/%s/%s/%s/%s", z, layer, lv, variable)
}

func loadLayer(s *icechunk.Session, name string) (*layerInfo, error) {
	attrs, err := s.Attributes("/layers/" + name)
	if errors.Is(err, icechunk.ErrNodeNotFound) {
		return nil, fmt.Errorf("%w: %q", ErrNoLayer, name)
	}
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(attrs[layerAttr])
	if err != nil {
		return nil, err
	}
	l := &layerInfo{}
	if err := json.Unmarshal(raw, l); err != nil {
		return nil, fmt.Errorf("utmdb: layer %q: %w", name, err)
	}
	if l.native, err = space.ParseLevel(l.Native); err != nil {
		return nil, fmt.Errorf("utmdb: layer %q: %w", name, err)
	}
	if err := validateDims(l.Dims); err != nil {
		return nil, fmt.Errorf("utmdb: layer %q: %w", name, err)
	}
	l.zones = space.Zones()
	if l.Zones != nil {
		if len(l.Zones) == 0 {
			return nil, fmt.Errorf("utmdb: layer %q lists no zones", name)
		}
		l.zones = nil
		for _, id := range l.Zones {
			z, err := space.ParseZone(id)
			if err != nil {
				return nil, fmt.Errorf("utmdb: layer %q: %w", name, err)
			}
			if slices.Contains(l.zones, z) {
				return nil, fmt.Errorf("utmdb: layer %q: %w: duplicate zone %s", name, ErrInvalidLayer, z)
			}
			l.zones = append(l.zones, z)
		}
	}
	return l, nil
}

func (l *Layer) validate() error {
	if !layerName.MatchString(l.Name) {
		return fmt.Errorf("%w: name %q", ErrInvalidLayer, l.Name)
	}
	if !slices.Contains(space.Levels(), l.Native) {
		return fmt.Errorf("%w: %q has no native level on the ladder", ErrInvalidLayer, l.Name)
	}
	switch l.SpatialChunk {
	case 0, space.ChunkCells, 500, 250:
	default:
		return fmt.Errorf("%w: spatial chunk %d: want 1000, 500 or 250", ErrInvalidLayer, l.SpatialChunk)
	}
	if l.Zones != nil && len(l.Zones) == 0 {
		return fmt.Errorf("%w: %q lists no zones: a nil list means every zone", ErrInvalidLayer, l.Name)
	}
	for i, z := range l.Zones {
		if slices.Contains(l.Zones[:i], z) {
			return fmt.Errorf("%w: duplicate zone %s", ErrInvalidLayer, z)
		}
	}
	return validateDims(l.Dims)
}

func validateDims(dims []Dim) error {
	names := make(map[string]bool, len(dims))
	for _, d := range dims {
		if d.Name == "" || d.Name == "y" || d.Name == "x" || d.Size == 0 || d.Chunk > d.Size {
			return fmt.Errorf("%w: dimension %+v", ErrInvalidLayer, d)
		}
		if names[d.Name] {
			return fmt.Errorf("%w: duplicate dimension %q", ErrInvalidLayer, d.Name)
		}
		names[d.Name] = true
	}
	return nil
}

func (l *Layer) variables() []Variable {
	return append([]Variable{{l.Name, l.DataType, l.Fill, l.ScaleFactor, l.AddOffset, l.Units, l.LongName, l.Aggregate}}, l.Extra...)
}

// resampling names an aggregate in the multiscales layout.
func resampling(a Aggregate) string {
	if a == Mean {
		return "average"
	}
	return string(a)
}

// groupResampling is the multiscales resampling_method of a layer's group in a
// zone: the aggregate its variables share, or "" if they differ. The convention
// has no per-variable method, and the group's is the default for every array
// under it. Each variable's aggregate is in the layer's utm:layer.
func groupResampling(vars []Variable) string {
	for _, v := range vars[1:] {
		if v.Aggregate != vars[0].Aggregate {
			return ""
		}
	}
	return resampling(vars[0].Aggregate)
}

// CreateLayer makes a layer's groups and arrays in every zone it uses, in one
// commit of its own.
func (db *DB) CreateLayer(ctx context.Context, l Layer) error {
	if err := l.validate(); err != nil {
		return err
	}
	if l.SpatialChunk == 0 {
		l.SpatialChunk = space.ChunkCells
	}
	if l.Aggregate == "" {
		l.Aggregate = Mean
	}
	zones := l.Zones
	if zones == nil {
		zones = space.Zones()
	}
	for _, z := range zones {
		if !slices.Contains(space.Zones(), z) {
			return fmt.Errorf("%w: zone %d", ErrInvalidLayer, uint8(z))
		}
	}
	compressors := l.Compressors
	if compressors == nil {
		compressors = []zarr.CodecSpec{zarr.Blosc("zstd", 5, "shuffle")}
	}

	s, err := db.repo.WritableSession(ctx, db.Branch)
	if err != nil {
		return err
	}
	if _, err := s.Node("/layers/" + l.Name); err == nil {
		return fmt.Errorf("%w: %q exists", ErrInvalidLayer, l.Name)
	}

	info := layerInfo{Name: l.Name, Native: l.Native.String(), Vertical: l.VerticalDatum,
		Dims: l.Dims, SpatialChunk: l.SpatialChunk, Provenance: l.Provenance}
	if l.Zones != nil {
		for _, z := range zones {
			info.Zones = append(info.Zones, z.String())
		}
	}
	vars := l.variables()
	names := map[string]bool{}
	for i := range vars {
		v := &vars[i]
		if !layerName.MatchString(v.Name) || names[v.Name] {
			return fmt.Errorf("%w: variable %q", ErrInvalidLayer, v.Name)
		}
		names[v.Name] = true
		if v.Aggregate == "" {
			v.Aggregate = Mean
		}
		if v.Aggregate != Mean && v.Aggregate != Mode && v.Aggregate != Sum {
			return fmt.Errorf("%w: aggregate %q", ErrInvalidLayer, v.Aggregate)
		}
		dt, err := zarr.ParseDataType(v.DataType)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidLayer, err)
		}
		if err := checkDataType(dt); err != nil {
			return err
		}
		if v.Fill == nil {
			if dt.Kind != zarr.KindFloat {
				return fmt.Errorf("%w: integer variable %q needs a fill value", ErrInvalidLayer, v.Name)
			}
			v.Fill = math.NaN()
			if dt.Size == 4 {
				v.Fill = float32(math.NaN())
			}
		}
		bytesPerChunk := uint64(dt.Size) * l.SpatialChunk * l.SpatialChunk
		for _, d := range l.Dims {
			bytesPerChunk *= max(d.Chunk, 1)
		}
		if bytesPerChunk > maxChunkBytes {
			return fmt.Errorf("%w: variable %q has chunks of %d bytes, over %d", ErrInvalidLayer, v.Name, bytesPerChunk, maxChunkBytes)
		}
		info.Variables = append(info.Variables, varInfo{v.Name, v.DataType, v.Units, v.LongName, v.Aggregate})
	}
	if err := s.CreateGroup(ctx, "/layers/"+l.Name, map[string]any{layerAttr: info}); err != nil {
		return err
	}

	levels := append([]space.Level{l.Native}, l.Native.Overviews()...)
	var leadShape, leadChunk []uint64
	var dimNames []string
	for _, d := range l.Dims {
		leadShape = append(leadShape, d.Size)
		leadChunk = append(leadChunk, max(d.Chunk, 1))
		dimNames = append(dimNames, d.Name)
	}
	dimNames = append(dimNames, "y", "x")
	method := groupResampling(vars)
	for _, z := range zones {
		attrs, err := pyramidAttrs(z, levels, method)
		if err != nil {
			return err
		}
		if err := s.CreateGroup(ctx, fmt.Sprintf("/%s/%s", z, l.Name), attrs); err != nil {
			return err
		}
		for _, lv := range levels {
			if err := s.CreateGroup(ctx, fmt.Sprintf("/%s/%s/%s", z, l.Name, lv), nil); err != nil {
				return err
			}
			layout := space.Layout{Zone: z, Level: lv}
			rows, cols := layout.Shape()
			for _, v := range vars {
				a := levelAttrs(layout)
				if v.Units != "" {
					a["units"] = v.Units
				}
				if v.LongName != "" {
					a["long_name"] = v.LongName
				}
				if v.ScaleFactor != 0 {
					a["scale_factor"] = v.ScaleFactor
				}
				if v.AddOffset != 0 {
					a["add_offset"] = v.AddOffset
				}
				if f, ok := fillAttr(v.Fill); ok {
					a["_FillValue"] = f
				}
				spec := zarr.ArraySpec{
					Shape:          append(slices.Clone(leadShape), rows, cols),
					ChunkShape:     append(slices.Clone(leadChunk), l.SpatialChunk, l.SpatialChunk),
					DataType:       v.DataType,
					FillValue:      v.Fill,
					Compressors:    compressors,
					DimensionNames: dimNames,
					Attributes:     a,
				}
				if _, err := icezarr.CreateArray(ctx, s, arrayPath(z, l.Name, lv, v.Name), spec, nil); err != nil {
					return err
				}
			}
		}
	}
	_, err = s.Commit(ctx, "create layer "+l.Name, &icechunk.CommitOptions{Rebase: true})
	return err
}
