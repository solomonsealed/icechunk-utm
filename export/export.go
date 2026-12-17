// Package export writes a window of one zone, with its overview levels, as a
// Cloud Optimized GeoTIFF through geotiff-go. That is how GDAL versions without
// the Zarr conventions, and other GIS software, read the grid.
//
//	src, err := export.New(ctx, r, "elevation", w, nil)
//	err = cog.Write(ctx, out, src.Spec(), src)
//
// It is a package of its own so that a program that doesn't export, such as the
// update Worker, doesn't link geotiff-go.
package export

import (
	"context"
	"errors"
	"fmt"
	"slices"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

// ErrUnaligned means a window's edges don't lie on the cells of a level it
// would export. Align grows a window until they do.
var ErrUnaligned = errors.New("export: window isn't aligned with the level")

// southOffset is what a window south of the equator adds to its northings to
// be labelled EPSG:327zz.
const southOffset = 10_000_000

// tile is the COG's default tile side, GDAL's.
const tile = 512

// Options tunes an export.
type Options struct {
	// Variable defaults to the layer's own.
	Variable string
	// At is the index along the layer's dimensions before (y, x).
	At []uint64
	// Levels are the overviews, coarsest last: levels of the overview chain
	// above the window's, with the window's edges on their cells. If nil, they
	// are the chain's levels up to the first that fits in one 512 × 512 tile,
	// as GDAL's COG driver stops, or up to the last the window is aligned with.
	// Empty, there are none. Coarse cells are the grid's own, never resampled
	// again.
	Levels []space.Level
}

// A Source is a window of a layer and its overviews, as a cog.Source. It reads
// one window at a time, in the order the file needs them, in the layer's data
// type.
type Source struct {
	r       *utmdb.Reader
	layer   string
	read    utmdb.ReadOptions
	windows []space.Window // full resolution first, then each overview
	spec    cog.Spec
}

// New returns a Source for a window of a layer. The window's level is the
// file's full resolution.
func New(ctx context.Context, r *utmdb.Reader, layer string, w space.Window, opts *Options) (*Source, error) {
	if opts == nil {
		opts = &Options{}
	}
	a, err := r.Array(ctx, layer, w.Zone, w.Level, opts.Variable)
	if err != nil {
		return nil, err
	}
	rows, cols := w.Layout().Shape()
	if w.Rows == 0 || w.Cols == 0 || w.Row+w.Rows > rows || w.Col+w.Cols > cols {
		return nil, fmt.Errorf("export: window %+v outside the %d × %d cells of %s at %s", w, rows, cols, w.Zone, w.Level)
	}
	levels := opts.Levels
	if levels == nil {
		levels = defaultLevels(w)
	}
	s := &Source{r: r, layer: layer, read: utmdb.ReadOptions{Variable: opts.Variable, At: opts.At}, windows: []space.Window{w}}
	prev := w.Level
	for _, lv := range levels {
		if !slices.Contains(w.Level.Overviews(), lv) || lv <= prev {
			return nil, fmt.Errorf("export: %s isn't an overview above %s on the chain from %s", lv, prev, w.Level)
		}
		ow, ok := at(w, lv)
		if !ok {
			return nil, fmt.Errorf("%w: %+v at %s", ErrUnaligned, w, lv)
		}
		s.windows = append(s.windows, ow)
		prev = lv
	}
	if s.spec, err = spec(a, w); err != nil {
		return nil, err
	}
	return s, nil
}

// defaultLevels returns the chain's levels above a window's, up to the first
// that fits in one tile, or the last the window is aligned with.
func defaultLevels(w space.Window) []space.Level {
	var out []space.Level
	rows, cols := w.Rows, w.Cols
	for _, lv := range w.Level.Overviews() {
		if rows <= tile && cols <= tile {
			break
		}
		ow, ok := at(w, lv)
		if !ok {
			break
		}
		out = append(out, lv)
		rows, cols = ow.Rows, ow.Cols
	}
	return out
}

// at returns the window at a coarser level covering the same ground, and false
// if its edges don't lie on that level's cells. Zone extents are whole 100 km
// squares, so a window's edges are on a level's cells when its rows and columns
// are whole multiples of the factor between them.
func at(w space.Window, lv space.Level) (space.Window, bool) {
	if lv%w.Level != 0 {
		return space.Window{}, false
	}
	f := uint64(lv / w.Level)
	if w.Row%f != 0 || w.Col%f != 0 || w.Rows%f != 0 || w.Cols%f != 0 {
		return space.Window{}, false
	}
	return space.Window{Zone: w.Zone, Level: lv, Row: w.Row / f, Col: w.Col / f, Rows: w.Rows / f, Cols: w.Cols / f}, true
}

// Align returns the smallest window holding w whose edges lie on the cells of a
// coarser level, so an export of it can have every overview up to that level.
// It returns w if the level isn't a whole multiple of w's.
func Align(w space.Window, lv space.Level) space.Window {
	if lv <= w.Level || lv%w.Level != 0 {
		return w
	}
	f := uint64(lv / w.Level)
	rows, cols := w.Layout().Shape()
	row, col := w.Row/f*f, w.Col/f*f
	end := min((w.Row+w.Rows+f-1)/f*f, rows)
	colEnd := min((w.Col+w.Cols+f-1)/f*f, cols)
	return space.Window{Zone: w.Zone, Level: w.Level, Row: row, Col: col, Rows: end - row, Cols: colEnd - col}
}

// spec describes the file: the window's size and georeferencing, the layer's
// data type, its fill value as nodata, and its CF scale and offset as GDAL's.
func spec(a *zarr.Array, w space.Window) (cog.Spec, error) {
	l := w.Layout()
	c := w.Level.Cell()
	x0, y0 := l.XEdge(w.Col), l.YEdge(w.Row)
	epsg := w.Zone.EPSG()
	if w.Zone.IsUTM() && y0 <= 0 { // south of the equator: EPSG:327zz
		epsg += 100
		y0 += southOffset
	}
	s := cog.Spec{
		Width:     int(w.Cols),
		Height:    int(w.Rows),
		Bands:     1,
		DataType:  a.DataType().Name,
		EPSG:      epsg,
		Transform: [6]float64{x0, c, 0, y0, 0, -c},
		// Overviews are the grid's levels or none: never built here, where
		// the cells would differ from the grid's.
		Overviews: cog.Overviews{Mode: cog.OverviewsForceExisting},
	}
	nodata, err := noData(a)
	if err != nil {
		return cog.Spec{}, err
	}
	s.NoData = nodata
	attrs := a.Attributes()
	var band cog.BandInfo
	if v, ok := attrs["scale_factor"].(float64); ok && v != 0 && v != 1 {
		band.Scale = &v
	}
	if v, ok := attrs["add_offset"].(float64); ok && v != 0 {
		band.Offset = &v
	}
	band.Unit, _ = attrs["units"].(string)
	band.Description, _ = attrs["long_name"].(string)
	if band.Scale != nil || band.Offset != nil || band.Unit != "" || band.Description != "" {
		s.BandInfo = []cog.BandInfo{band}
	}
	return s, nil
}

// noData returns an array's fill value as the Spec takes it: integers exactly,
// floats as float64.
func noData(a *zarr.Array) (any, error) {
	vals, err := a.FillValue().Values()
	if err != nil {
		return nil, err
	}
	switch v := vals.(type) {
	case []int8:
		return int64(v[0]), nil
	case []int16:
		return int64(v[0]), nil
	case []int32:
		return int64(v[0]), nil
	case []int64:
		return v[0], nil
	case []uint8:
		return int64(v[0]), nil
	case []uint16:
		return int64(v[0]), nil
	case []uint32:
		return int64(v[0]), nil
	case []uint64:
		return v[0], nil
	case []float32:
		return float64(v[0]), nil
	case []float64:
		return v[0], nil
	}
	return nil, fmt.Errorf("export: fill value of type %T", vals)
}

// Spec returns the file's description. The caller can change what doesn't
// describe the pixels, such as Compress or BlockSize, before writing.
func (s *Source) Spec() cog.Spec { return s.spec }

// Window returns the window a level of the file holds: 0 for full resolution,
// i for the i-th overview.
func (s *Source) Window(level int) space.Window { return s.windows[level] }

// Levels implements cog.Source.
func (s *Source) Levels() []cog.Size {
	if len(s.windows) == 1 {
		return nil
	}
	out := make([]cog.Size, 0, len(s.windows)-1)
	for _, w := range s.windows[1:] {
		out = append(out, cog.Size{Width: int(w.Cols), Height: int(w.Rows)})
	}
	return out
}

// Read implements cog.Source.
func (s *Source) Read(ctx context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	if level < 0 || level >= len(s.windows) {
		return nil, fmt.Errorf("export: no level %d", level)
	}
	lw := s.windows[level]
	if w.Row < 0 || w.Col < 0 || w.Width <= 0 || w.Height <= 0 || uint64(w.Row+w.Height) > lw.Rows || uint64(w.Col+w.Width) > lw.Cols {
		return nil, fmt.Errorf("export: window %+v outside level %d of %d × %d", w, level, lw.Cols, lw.Rows)
	}
	sub := space.Window{Zone: lw.Zone, Level: lw.Level, Row: lw.Row + uint64(w.Row), Col: lw.Col + uint64(w.Col), Rows: uint64(w.Height), Cols: uint64(w.Width)}
	opts := s.read
	p, err := s.r.ReadWindow(ctx, s.layer, sub, &opts)
	if err != nil {
		return nil, err
	}
	return p.Values, nil
}

var _ cog.Source = (*Source)(nil)
