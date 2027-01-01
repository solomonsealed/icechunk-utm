package utmdb

import (
	"context"
	"errors"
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
	p.c.decode(out, p.Values.Data)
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
	// target's cells. The cell in the middle of the target decides, by its
	// shorter side on the ground. It may be 5% smaller than the level, because
	// projections aren't true to scale everywhere. If the level has too many
	// cells for one read, a coarser one is read, up to the size that the cells
	// have in the units of the target's CRS.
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
	level, coarsest := opts.Level, opts.Level
	if level == 0 {
		level, coarsest = levelFor(l, target), l.levelWithin(unitCell(target))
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
	// The zones come from the cells: the bounds of a map of the world can leave
	// out a cap that lies inside the map.
	zones := make([]space.Zone, target.Rows*target.Cols) // 0 for a cell that isn't on the ground
	lonlat := target.LonLat()
	for i := range zones {
		if lon, lat, ok := lonlat.At(i/target.Cols, i%target.Cols); ok {
			zones[i] = space.ZoneOf(lon, lat)
		}
	}
	for {
		out, err := r.mosaic(ctx, l, v, opts.At, target, zones, level, kernel)
		if level == coarsest || !errors.Is(err, warp.ErrTooLarge) {
			return out, err
		}
		level, _, _ = level.Parent()
	}
}

// mosaic warps one level onto a target whose cells belong to zones.
func (r *Reader) mosaic(ctx context.Context, l *layerInfo, v *varInfo, at []uint64, target space.Grid, zones []space.Zone, level space.Level, kernel warp.Kernel) ([]float64, error) {
	// Each zone fills the block of the target that holds its cells, and not all of
	// it: near a pole there are sixty of them.
	type block struct{ row, rowEnd, col, colEnd int }
	var blocks [space.UPSSouth + 1]block
	out := make([]float64, len(zones))
	for i, z := range zones {
		out[i] = math.NaN()
		row, col := i/target.Cols, i%target.Cols
		b := &blocks[z]
		if b.rowEnd == 0 {
			*b = block{row, row + 1, col, col + 1}
		}
		b.rowEnd, b.col, b.colEnd = row+1, min(b.col, col), max(b.colEnd, col+1)
	}
	var dst []float64
	var mask, valid []bool
	for _, z := range l.zones {
		b := blocks[z]
		if b.rowEnd == 0 {
			continue
		}
		part := space.Grid{CRS: target.CRS, Transform: target.Transform, Rows: b.rowEnd - b.row, Cols: b.colEnd - b.col}
		part.Transform[2], part.Transform[5] = target.Transform.Apply(float64(b.col), float64(b.row))
		n := part.Rows * part.Cols
		if cap(dst) < n {
			dst, mask, valid = make([]float64, n), make([]bool, n), make([]bool, n)
		}
		dst, mask, valid = dst[:n], mask[:n], valid[:n]
		clear(valid)
		// place returns the index of a cell of the block in the target.
		place := func(i int) int { return (b.row+i/part.Cols)*target.Cols + b.col + i%part.Cols }
		for i := range mask {
			mask[i] = zones[place(i)] == z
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
				nd, err := readRegion(ctx, a, at, rw)
				if err != nil {
					return nil, err
				}
				p := Piece{Window: rw, Values: nd, c: c}
				return p.Float64s(), nil
			},
		}
		if err := warp.Fill(ctx, raster, kernel, part, mask, dst, valid); err != nil {
			return nil, err
		}
		for i, ok := range valid {
			if ok {
				out[place(i)] = dst[i]
			}
		}
	}
	return out, nil
}

// levelFor returns the coarsest level no larger than the target's cells, or the
// layer's finest.
//
// The cells of a map differ in size. In longitude and latitude, and in Web
// Mercator, they shrink towards the poles, where some have no width at all. So
// the one in the middle decides, by its shorter side. At the edge of its area a
// projection can be 5% off, and cells of 100 m still read the 100 m level there.
func levelFor(l *layerInfo, target space.Grid) space.Level {
	return l.levelWithin(min(unitCell(target), middleCell(target)*1.05))
}

// levelWithin returns the coarsest level with cells no larger than cell metres,
// or the finest.
func (l *layerInfo) levelWithin(cell float64) space.Level {
	best := l.native
	for _, lv := range l.levels() {
		if lv.Cell() <= cell*(1+1e-9) {
			best = lv
		}
	}
	return best
}

// unitCell returns the length of a grid's cells along its rows in metres, as the
// CRS's units have it.
func unitCell(g space.Grid) float64 {
	unit := g.CRS.Units()
	if g.CRS.IsGeographic() || g.CRS.IsRotated() {
		unit = 111_000
	}
	return math.Hypot(g.Transform[0], g.Transform[3]) * unit
}

// middleCell returns the shorter side on the ground, in metres, of the cell in
// the middle of a grid. It is infinite if the middle isn't on the ground.
func middleCell(g space.Grid) float64 {
	at := func(col, row float64) (p [3]float64, ok bool) {
		lon, lat, err := g.CRS.Inverse(g.Transform.Apply(col, row))
		if err == nil {
			p[0], p[1], p[2] = space.LonLatCRS().Geocentric(lon, lat, 0)
		}
		return p, err == nil
	}
	col, row := float64(g.Cols)/2, float64(g.Rows)/2
	middle, ok := at(col, row)
	short := math.Inf(1)
	for _, half := range [2][2]float64{{0.5, 0}, {0, 0.5}} {
		a, okA := at(col-half[0], row-half[1])
		b, okB := at(col+half[0], row+half[1])
		if ok && okA && okB { // by way of the middle, as a cell can go around the world
			short = min(short, distance(a, middle)+distance(middle, b))
		}
	}
	return short
}

func distance(a, b [3]float64) float64 {
	return math.Hypot(math.Hypot(a[0]-b[0], a[1]-b[1]), a[2]-b[2])
}
