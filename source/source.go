// Package source holds the sources Update takes values from: a function of
// position, an array in memory, and any raster geozarr-go can open, and the
// datum shifts that bring a source into the grid's frame.
package source

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
	zarr "github.com/solomonsealed/zarr-go"
)

// Func is a source computed from longitude and latitude at each cell centre.
// It is exact, so tests of where cells land carry no interpolation error.
type Func struct {
	// Box bounds the cells the function answers for.
	Box space.Box
	// At returns a cell's value, and false to leave the cell alone. A NaN value
	// erases the cell.
	At func(lon, lat float64) (float64, bool)
	// Vertical is the vertical datum of the values, if they are heights.
	Vertical string
}

// Bounds implements utmdb.Source.
func (f Func) Bounds(context.Context) (space.Box, error) { return f.Box, nil }

// Frame implements utmdb.Source.
func (f Func) Frame() space.Frame { return space.Frame{Horizontal: space.WGS84, Vertical: f.Vertical} }

// Fill implements utmdb.Source.
func (f Func) Fill(_ context.Context, w space.Window, dst []float64, valid []bool) error {
	g := w.Grid()
	east := f.Box.East
	if f.Box.West > f.Box.East {
		east += 360
	}
	for r := range g.Rows {
		for c := range g.Cols {
			x, y := g.Centre(r, c)
			lon, lat, err := g.CRS.Inverse(x, y)
			if err != nil {
				continue
			}
			if lat < f.Box.South || lat > f.Box.North {
				continue
			}
			if l := f.Box.West + math.Mod(lon-f.Box.West+720, 360); l > east {
				continue
			}
			if v, ok := f.At(lon, lat); ok {
				i := r*g.Cols + c
				dst[i], valid[i] = v, true
			}
		}
	}
	return nil
}

// FrameOf returns the frame of a CRS, with heights in vertical, and with what
// over gives in its place: a horizontal frame replaces the CRS's, and its
// datum. WGS 84's ellipsoid is what can be told from a CRS alone: anything
// else, such as NAD83's GRS80, isn't this grid's frame, and has the datum the
// CRS names.
func FrameOf(crs *geozarr.CRS, vertical string, over *space.Frame) space.Frame {
	f := space.Frame{Horizontal: crs.String(), Vertical: vertical, Datum: crs.Datum}
	if a, rf := crs.Ellipsoid(); a == 6378137 && math.Abs(rf-298.257223563) < 1e-6 {
		f.Horizontal, f.Datum = space.WGS84, ""
	}
	if over == nil {
		return f
	}
	if over.Horizontal != "" {
		f.Horizontal, f.Datum = over.Horizontal, over.Datum
	} else if over.Datum != "" {
		f.Datum = over.Datum
	}
	if over.Vertical != "" {
		f.Vertical = over.Vertical
	}
	if over.Epoch != 0 {
		f.Epoch = over.Epoch
	}
	return f
}

func boundsOf(g space.Grid) (space.Box, error) {
	b, err := g.Bounds()
	if err != nil {
		return b, err
	}
	if b.West < -180 || b.East > 180 {
		// Rounding can leave a full turn a little short. Wrapped, its two edges
		// are one meridian, and a box between them would hold nothing.
		if b.East-b.West >= 360-1e-9 {
			b.West, b.East = -180, 180
		} else {
			b.West, b.East = space.WrapLon(b.West), space.WrapLon(b.East)
		}
	}
	return b, nil
}

// Array is a source in memory: a 2-D array on a grid.
type Array struct {
	// Values is the array, (y, x).
	Values *zarr.NDArray
	// CRS and Transform georeference it.
	CRS       *geozarr.CRS
	Transform geozarr.Affine
	// NoData, if set, is a value meaning no data, besides NaN.
	NoData *float64
	// Kernel is how cells are sampled, Bilinear by default.
	Kernel warp.Kernel
	// SourceFrame overrides the frame worked out from the CRS.
	SourceFrame *space.Frame

	once   sync.Once
	vals   []float64
	valErr error
}

// Bounds implements utmdb.Source.
func (a *Array) Bounds(context.Context) (space.Box, error) {
	if len(a.Values.Shape) != 2 {
		return space.Box{}, fmt.Errorf("source: array of shape %v isn't 2-D", a.Values.Shape)
	}
	return boundsOf(a.grid())
}

// Frame implements utmdb.Source.
func (a *Array) Frame() space.Frame {
	if a.SourceFrame != nil {
		return *a.SourceFrame
	}
	return FrameOf(a.CRS, "", nil)
}

func (a *Array) grid() space.Grid {
	return space.Grid{CRS: a.CRS, Transform: a.Transform, Rows: int(a.Values.Shape[0]), Cols: int(a.Values.Shape[1])}
}

// Fill implements utmdb.Source.
func (a *Array) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	a.once.Do(func() { // the values once, however many chunks they reach
		if a.vals, a.valErr = a.Values.Float64s(); a.valErr == nil {
			maskNoData(a.vals, a.NoData)
		}
	})
	if a.valErr != nil {
		return a.valErr
	}
	g := a.grid()
	r := &warp.Raster{Grid: g, Read: func(_ context.Context, row, col, rows, cols int) ([]float64, error) {
		out := make([]float64, rows*cols)
		for i := range rows {
			copy(out[i*cols:(i+1)*cols], a.vals[(row+i)*g.Cols+col:])
		}
		return out, nil
	}}
	return warp.Fill(ctx, r, a.Kernel, w.Grid(), nil, dst, valid)
}

func maskNoData(v []float64, nodata *float64) {
	if nodata == nil {
		return
	}
	for i, x := range v {
		if x == *nodata {
			v[i] = math.NaN()
		}
	}
}

// RasterOptions tunes NewRaster.
type RasterOptions struct {
	// At gives the index along each dimension that isn't spatial.
	At map[string]uint64
	// Kernel is how cells are sampled, Bilinear by default.
	Kernel warp.Kernel
	// CRS overrides the variable's, or gives one it lacks.
	CRS *geozarr.CRS
	// NoData, if set, is a decoded value meaning no data, besides NaN.
	NoData *float64
	// Frame overrides what it gives of the frame worked out from the CRS: a
	// horizontal frame replaces the CRS's, and its datum. Files don't always
	// say: a height's vertical datum usually has to be given here, and a
	// coordinate epoch always does.
	Frame *space.Frame
	// Geoids relate the vertical datums Shift moves heights between, the
	// raster's and its layer's, to ellipsoidal heights.
	Geoids []Geoid
	// MaxCells limits one read: warp.MaxReadCells if zero. A window that needs
	// more is filled in pieces.
	MaxCells int
	// Cache, if set, keeps decoded chunks of the raster from one fill to the
	// next. A fill whose chunks don't all fit in it reads without it.
	Cache *BlockCache
	// CacheKey, if set, names the dataset in the cache, so that a raster that is
	// opened again finds the chunks of the first. Only datasets with the same
	// cells may have the same key.
	CacheKey string
}

// Raster is a variable of a geozarr-go Dataset as a source: Zarr, Icechunk, or
// anything else geozarr-go can open.
type Raster struct {
	id     any // in the cache
	opts   RasterOptions
	v      *geozarr.Variable
	grid   space.Grid
	frame  space.Frame
	start  []uint64
	count  []uint64
	ry, rx int
	shift  *Shift
}

// NewRaster returns a variable of a dataset as a source.
func NewRaster(ctx context.Context, ds *geozarr.Dataset, name string, opts *RasterOptions) (*Raster, error) {
	if opts == nil {
		opts = &RasterOptions{}
	}
	v := ds.Variable(name)
	if v == nil {
		return nil, fmt.Errorf("source: no variable %q", name)
	}
	g, err := ds.Grid(ctx, name)
	if err != nil {
		return nil, err
	}
	crs, err := rasterCRS(ds, v, g, opts)
	if err != nil {
		return nil, err
	}
	t, err := g.Transform(true)
	if err != nil {
		return nil, err
	}
	s := &Raster{id: &rasterID{}, opts: *opts, v: v, ry: -1, rx: -1}
	s.start, s.count = make([]uint64, len(v.Dims)), make([]uint64, len(v.Dims))
	for i, d := range v.Dims {
		switch d {
		case g.YDim:
			s.ry = i
		case g.XDim:
			s.rx = i
		default:
			at, ok := opts.At[d]
			if !ok {
				return nil, fmt.Errorf("source: variable %q needs an index along %q", name, d)
			}
			s.start[i], s.count[i] = at, 1
		}
	}
	if s.ry < 0 || s.rx < 0 || s.ry > s.rx {
		return nil, fmt.Errorf("source: variable %q has dimensions %v, want y before x", name, v.Dims)
	}
	if opts.CacheKey != "" {
		s.id = fmt.Sprintf("%q %q %d", opts.CacheKey, name, s.start)
	}
	s.grid = space.Grid{CRS: crs, Transform: t, Rows: g.Height, Cols: g.Width}
	s.frame = FrameOf(crs, "", opts.Frame)
	return s, nil
}

// rasterCRS finds a variable's CRS: the one given, then the one rioxarray finds,
// then its grid mapping. xarray leaves a grid mapping as a data variable unless
// something names it as a coordinate, which is where rio.write_crs leaves it.
func rasterCRS(ds *geozarr.Dataset, v *geozarr.Variable, g *geozarr.Grid, opts *RasterOptions) (*geozarr.CRS, error) {
	if opts.CRS != nil {
		return opts.CRS, nil
	}
	crs, err := g.CRS()
	if err != nil || crs != nil {
		return crs, err
	}
	if name, ok := v.Attributes["grid_mapping"].(string); ok {
		if gm := ds.Variable(name); gm != nil {
			return geozarr.CRSFromCF(gm.Attributes)
		}
	}
	return nil, fmt.Errorf("source: variable %q has no CRS", v.Name)
}

// Bounds implements utmdb.Source.
func (s *Raster) Bounds(context.Context) (space.Box, error) {
	b, err := boundsOf(s.grid)
	if err != nil || s.shift == nil {
		return b, err
	}
	return s.shift.widen(b), nil
}

// Frame implements utmdb.Source.
func (s *Raster) Frame() space.Frame { return s.frame }

// Shift implements utmdb.Shifter: it returns the raster with positions in
// the grid's frame, and heights in vertical through RasterOptions.Geoids.
func (s *Raster) Shift(vertical string) (Source, error) {
	sh, err := NewShift(s.grid.CRS, s.frame, vertical, s.opts.Geoids)
	if err != nil {
		return nil, err
	}
	c := *s
	c.shift = sh
	c.frame = space.Frame{Horizontal: space.WGS84, Vertical: s.frame.Vertical}
	if vertical != "" {
		c.frame.Vertical = vertical
	}
	return &c, nil
}

// Grid returns the raster's lattice.
func (s *Raster) Grid() space.Grid { return s.grid }

func (s *Raster) read(ctx context.Context, row, col, rows, cols int) ([]float64, error) {
	r := region{row, col, rows, cols}
	values, err := s.readValues(ctx, r)
	if err != nil {
		return nil, err
	}
	out, err := values.Float64s()
	if err != nil {
		return nil, err
	}
	maskNoData(out, s.opts.NoData)
	return out, nil
}

func (s *Raster) readValues(ctx context.Context, r region) (*zarr.NDArray, error) {
	if s.opts.Cache != nil {
		if b, ok := s.blocksOf(r); ok {
			return s.readCached(ctx, r, b)
		}
	}
	return s.readRegion(ctx, r)
}

func (s *Raster) readRegion(ctx context.Context, r region) (*zarr.NDArray, error) {
	start, count := append([]uint64(nil), s.start...), append([]uint64(nil), s.count...)
	start[s.ry], count[s.ry] = uint64(r.row), uint64(r.rows)
	start[s.rx], count[s.rx] = uint64(r.col), uint64(r.cols)
	d, err := s.v.ReadRegion(ctx, start, count)
	if err != nil {
		return nil, err
	}
	if d.Values == nil {
		return nil, fmt.Errorf("source: variable %q doesn't decode to numbers", s.v.Name)
	}
	return d.Values, nil
}

// Fill implements utmdb.Source. Where more raster cells lie under a window than
// one read may hold, as when the raster is much finer than the grid, it fills
// the window by halves.
func (s *Raster) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	err := s.fill(ctx, w, dst, valid)
	if !errors.Is(err, warp.ErrTooLarge) || w.Rows <= 1 && w.Cols <= 1 {
		return err
	}
	a, b := w, w
	if w.Rows >= w.Cols {
		// Whole rows follow each other in dst, so each half has a part of it.
		a.Rows = w.Rows / 2
		b.Row, b.Rows = w.Row+a.Rows, w.Rows-a.Rows
		if err := s.Fill(ctx, a, dst[:a.Len()], valid[:a.Len()]); err != nil {
			return err
		}
		return s.Fill(ctx, b, dst[a.Len():w.Len()], valid[a.Len():w.Len()])
	}
	a.Cols = w.Cols / 2
	b.Col, b.Cols = w.Col+a.Cols, w.Cols-a.Cols
	for _, half := range [2]space.Window{a, b} {
		values, filled := make([]float64, half.Len()), make([]bool, half.Len())
		if err := s.Fill(ctx, half, values, filled); err != nil {
			return err
		}
		for row := range half.Rows {
			for col := range half.Cols {
				if i, j := row*half.Cols+col, row*w.Cols+half.Col-w.Col+col; filled[i] {
					dst[j], valid[j] = values[i], true
				}
			}
		}
	}
	return nil
}

func (s *Raster) fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	r := &warp.Raster{Grid: s.grid, Read: s.read, MaxCells: s.opts.MaxCells}
	if s.shift == nil {
		return warp.Fill(ctx, r, s.opts.Kernel, w.Grid(), nil, dst, valid)
	}
	r.Shift = func(lon, lat float64) (float64, float64, bool) {
		lon, lat, err := s.shift.Inverse(lon, lat)
		return lon, lat, err == nil
	}
	g := w.Grid()
	if err := warp.Fill(ctx, r, s.opts.Kernel, g, nil, dst, valid); err != nil {
		return err
	}
	s.shift.heights(g, dst, valid)
	return nil
}
