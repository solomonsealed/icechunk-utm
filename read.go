package utmdb

import (
	"context"
	"fmt"
	"iter"
	"math"
	"slices"
	"sync"

	geozarr "github.com/solomonsealed/geozarr-go"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/icezarr"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
	zarr "github.com/solomonsealed/zarr-go"
)

// MaxReadCells is the most cells a read holds unless its options say.
const MaxReadCells = 1 << 28

// A Reader reads one snapshot. It is safe for concurrent use.
type Reader struct {
	s *icechunk.Session

	mu     sync.Mutex
	layers map[string]*layerInfo
}

// OpenReader opens an existing grid for reading at v. If v names a branch or
// tag, it is resolved once. Grid validation and reads use the same snapshot.
func OpenReader(ctx context.Context, st storage.Storage, opts *icechunk.Options, v icechunk.Version) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	repo, err := icechunk.Open(ctx, st, opts)
	if err != nil {
		return nil, err
	}
	s, err := repo.ReadonlySession(ctx, v)
	if err != nil {
		return nil, err
	}
	if err := checkGrid(s); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Reader{s: s, layers: map[string]*layerInfo{}}, nil
}

// Reader opens a branch, tag or snapshot for reading. The grid is checked at
// that version, as OpenReader does.
func (db *DB) Reader(ctx context.Context, v icechunk.Version) (*Reader, error) {
	s, err := db.repo.ReadonlySession(ctx, v)
	if err != nil {
		return nil, err
	}
	if err := checkGrid(s); err != nil {
		return nil, err
	}
	return &Reader{s: s, layers: map[string]*layerInfo{}}, nil
}

// SnapshotID returns the concrete snapshot this reader opened.
func (r *Reader) SnapshotID() icechunk.SnapshotID { return r.s.SnapshotID() }

// Ancestry lists this reader's snapshot and its ancestors, newest first.
func (r *Reader) Ancestry(ctx context.Context) iter.Seq2[icechunk.SnapshotInfo, error] {
	return r.s.Repository().Ancestry(ctx, icechunk.AtSnapshot(r.SnapshotID()))
}

func (r *Reader) layer(name string) (*layerInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.layers[name]; l != nil {
		return l, nil
	}
	l, err := loadLayer(r.s, name)
	if err != nil {
		return nil, err
	}
	r.layers[name] = l
	return l, nil
}

// ReadOptions tunes reads.
type ReadOptions struct {
	// Variable defaults to the layer's own.
	Variable string
	// At is the index along the layer's dimensions before (y, x).
	At []uint64
	// MaxCells limits one piece: MaxReadCells if zero.
	MaxCells int
}

// A Piece is a block of cells of one zone.
type Piece struct {
	Window space.Window
	// Values holds the stored values, (y, x).
	Values *zarr.NDArray

	c *codec
}

// Float64s returns the piece's physical values, row-major, NaN for no data.
func (p *Piece) Float64s() []float64 {
	out := make([]float64, p.Window.Len())
	for i := range out {
		out[i] = p.c.decode(p.Values.Data, i)
	}
	return out
}

// Transform returns the piece's affine transform, in its zone's coordinates.
func (p *Piece) Transform() geozarr.Affine { return p.Window.Grid().Transform }

// Read returns the cells of a box at a level, the layer's native level if zero.
// A box one zone holds, which any box up to 10 km is, comes back as one piece
// with no resampling. Otherwise there is one piece per zone the box's points
// belong to. A piece is a rectangle in its zone's coordinates, so it can hold
// cells outside the box, and a rectangle in a zone's coordinates only holds
// values the zone stores: Mosaic is what joins pieces.
func (r *Reader) Read(ctx context.Context, layer string, box space.Box, level space.Level, opts *ReadOptions) ([]*Piece, error) {
	l, err := r.layer(layer)
	if err != nil {
		return nil, err
	}
	if level == 0 {
		level = l.native
	}
	var windows []space.Window
	if w, ok := space.Fit(box, level); ok {
		windows = []space.Window{w}
	} else {
		windows = space.Primary(box, level)
	}
	var out []*Piece
	for _, w := range windows {
		if !l.hasZone(w.Zone) {
			continue
		}
		p, err := r.ReadWindow(ctx, layer, w, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func (r *Reader) open(ctx context.Context, l *layerInfo, z space.Zone, lv space.Level, variable string) (*zarr.Array, *codec, error) {
	if !l.hasZone(z) {
		return nil, nil, fmt.Errorf("%w: %s in %q", ErrZone, z, l.Name)
	}
	if !l.hasLevel(lv) {
		return nil, nil, fmt.Errorf("%w: level %s of %q", ErrNoLayer, lv, l.Name)
	}
	v, err := l.variable(variable)
	if err != nil {
		return nil, nil, err
	}
	a, err := icezarr.OpenArray(ctx, r.s, arrayPath(z, l.Name, lv, v.Name), nil)
	if err != nil {
		return nil, nil, err
	}
	c, err := newCodec(a)
	return a, c, err
}

// Array opens a variable's array at one level of one zone, for what a Piece
// doesn't carry: its data type, fill value and CF attributes. The variable
// defaults to the layer's own.
func (r *Reader) Array(ctx context.Context, layer string, z space.Zone, lv space.Level, variable string) (*zarr.Array, error) {
	l, err := r.layer(layer)
	if err != nil {
		return nil, err
	}
	a, _, err := r.open(ctx, l, z, lv, variable)
	return a, err
}

// ReadWindow returns the cells of a window. Absent chunks read as no data.
func (r *Reader) ReadWindow(ctx context.Context, layer string, w space.Window, opts *ReadOptions) (*Piece, error) {
	if opts == nil {
		opts = &ReadOptions{}
	}
	l, err := r.layer(layer)
	if err != nil {
		return nil, err
	}
	if err := l.checkAt(opts.At); err != nil {
		return nil, err
	}
	limit := opts.MaxCells
	if limit == 0 {
		limit = MaxReadCells
	}
	if w.Rows*w.Cols > uint64(limit) {
		return nil, fmt.Errorf("%w: a read of %d × %d cells", ErrTooLarge, w.Rows, w.Cols)
	}
	a, c, err := r.open(ctx, l, w.Zone, w.Level, opts.Variable)
	if err != nil {
		return nil, err
	}
	nd, err := readRegion(ctx, a, opts.At, w)
	if err != nil {
		return nil, err
	}
	return &Piece{Window: w, Values: nd, c: c}, nil
}

// readRegion reads a window at an index along the dimensions before (y, x), as
// (y, x).
func readRegion(ctx context.Context, a *zarr.Array, at []uint64, w space.Window) (*zarr.NDArray, error) {
	start := append(slices.Clone(at), w.Row, w.Col)
	count := make([]uint64, len(at)+2)
	for i := range at {
		count[i] = 1
	}
	count[len(at)], count[len(at)+1] = w.Rows, w.Cols
	nd, err := a.Read(ctx, start, count)
	if err != nil {
		return nil, err
	}
	nd.Shape = []uint64{w.Rows, w.Cols}
	return nd, nil
}

// MosaicOptions tunes Mosaic.
type MosaicOptions struct {
	// Variable defaults to the layer's own.
	Variable string
	// At is the index along the layer's dimensions before (y, x).
	At []uint64
	// Level is the level read: if zero, the coarsest no larger than the
	// target's cells.
	Level space.Level
	// Kernel is how cells are sampled. It defaults to Bilinear, or Nearest for
	// a Mode variable.
	Kernel *warp.Kernel
}

// Mosaic warps the layer onto a grid the caller names, row-major, NaN for no
// data. Each target cell comes from the zone its centre belongs to. The overlap
// keeps kernels inside stored data, so there are no holes along zone edges.
//
// The 0.1% holds only inside a zone: at the equator a UTM target has +0.51%
// scale error at 6° from its central meridian and +3.5% at 15°, so a wide target
// should use a CRS made for its area.
func (r *Reader) Mosaic(ctx context.Context, layer string, target space.Grid, opts *MosaicOptions) ([]float64, error) {
	if opts == nil {
		opts = &MosaicOptions{}
	}
	l, err := r.layer(layer)
	if err != nil {
		return nil, err
	}
	if err := l.checkAt(opts.At); err != nil {
		return nil, err
	}
	v, err := l.variable(opts.Variable)
	if err != nil {
		return nil, err
	}
	level := opts.Level
	if level == 0 {
		level = levelFor(l, target)
	}
	kernel := warp.Bilinear
	if v.Aggregate == Mode {
		kernel = warp.Nearest
	}
	if opts.Kernel != nil {
		kernel = *opts.Kernel
	}
	if _, err := target.Bounds(); err != nil {
		return nil, err // the target isn't on the ground
	}
	out := make([]float64, target.Rows*target.Cols)
	// The zones come from the cells: the bounds of a map of the world can leave
	// out a cap that lies inside the map.
	zones := make([]space.Zone, len(out)) // 0 for a cell that isn't on the ground
	var used [space.UPSSouth + 1]bool
	lonlat := target.LonLat()
	for i := range out {
		out[i] = math.NaN()
		if lon, lat, ok := lonlat.At(i/target.Cols, i%target.Cols); ok {
			zones[i] = space.ZoneOf(lon, lat)
			used[zones[i]] = true
		}
	}
	mask := make([]bool, len(out))
	dst := make([]float64, len(out))
	valid := make([]bool, len(out))
	for _, z := range l.zones {
		if !used[z] {
			continue
		}
		for i := range mask {
			mask[i] = zones[i] == z
		}
		a, c, err := r.open(ctx, l, z, level, v.Name)
		if err != nil {
			return nil, err
		}
		layout := space.Layout{Zone: z, Level: level}
		rows, cols := layout.Shape()
		raster := &warp.Raster{
			Grid: space.Grid{CRS: z.CRS(), Transform: layout.Transform(), Rows: int(rows), Cols: int(cols)},
			Read: func(ctx context.Context, row, col, nrows, ncols int) ([]float64, error) {
				rw := space.Window{Zone: z, Level: level, Row: uint64(row), Col: uint64(col), Rows: uint64(nrows), Cols: uint64(ncols)}
				nd, err := readRegion(ctx, a, opts.At, rw)
				if err != nil {
					return nil, err
				}
				p := Piece{Window: rw, Values: nd, c: c}
				return p.Float64s(), nil
			},
		}
		clear(valid)
		if err := warp.Fill(ctx, raster, kernel, target, mask, dst, valid); err != nil {
			return nil, err
		}
		for i, ok := range valid {
			if ok {
				out[i] = dst[i]
			}
		}
	}
	return out, nil
}

// levelFor returns the coarsest level no larger than the target's cells, or
// the layer's finest.
func levelFor(l *layerInfo, target space.Grid) space.Level {
	cell := math.Hypot(target.Transform[0], target.Transform[3])
	if target.CRS.IsGeographic() {
		cell *= 111_000
	}
	best := l.native
	for _, lv := range l.levels() {
		if lv.Cell() <= cell*(1+1e-9) {
			best = lv
		}
	}
	return best
}
