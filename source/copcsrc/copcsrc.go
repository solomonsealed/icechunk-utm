// Package copcsrc is a COPC point cloud as a source for utmdb.Update. Each
// zone grids the points themselves onto its own lattice, after a datum shift,
// with copc-go's grid, as PDAL's writers.gdal grids them: no value is
// resampled twice. A window reads the octree's nodes it reaches one at a
// time, and a Cache of limited size keeps them for the next window, so a file
// needn't fit in memory.
package copcsrc

import (
	"context"
	"errors"
	"fmt"
	"math"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/grid"
	"github.com/solomonsealed/copc-go/las"
	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// Options tunes New.
type Options struct {
	// Stat is what a cell holds of the points that reach it: grid.Min, the
	// zero value, or grid.Max, grid.Mean or grid.Count.
	Stat grid.Stat
	// Keep, if set, picks the points to count: the ground's, class 2, for an
	// elevation model, say. It must allow concurrent calls when Update runs
	// more than one chunk at a time, and must not change the points, which other
	// windows use too.
	Keep func(p *las.Points, i int) bool
	// Fields are the columns Keep reads besides X, Y and Z, such as
	// las.Classification.
	Fields las.Field
	// Radius is how far a point reaches, in metres: a cell's side times the
	// square root of 2 by default, as in writers.gdal.
	Radius float64
	// Bin counts a point in the one cell it falls in, as writers.gdal's
	// binmode does.
	Bin bool
	// Resolution, if set, reads the octree down to the level whose spacing
	// is at most this, as copc.Query does.
	Resolution float64
	// CRS overrides the file's.
	CRS *geozarr.CRS
	// Frame overrides what it gives of the frame worked out from the CRS, as
	// source.RasterOptions.Frame does. USGS 3DEP's files say NAD83: their
	// positions are NAD83(2011)'s, which Frame.Datum gives.
	Frame *space.Frame
	// Geoids relate the vertical datums Shift moves heights between, the
	// file's and its layer's, to ellipsoidal heights.
	Geoids []source.Geoid
	// Cache keeps decoded nodes for the next windows. If nil, the source gets
	// one of DefaultCacheBytes.
	Cache *Cache
}

// A Source is a COPC file as a source: a utmdb.Source, and a utmdb.Shifter.
// Heights are taken to be in metres.
type Source struct {
	f           *copc.File
	opts        Options
	crs         *geozarr.CRS
	nativeFrame space.Frame
	frame       space.Frame
	shift       *source.Shift
}

// New returns a COPC file as a source. Its vertical datum is the one its CRS
// names, unless Options.Frame gives one.
func New(f *copc.File, opts *Options) (*Source, error) {
	if f == nil {
		return nil, errors.New("copcsrc: a COPC file is required")
	}
	if opts == nil {
		opts = &Options{}
	}
	if opts.Stat > grid.Count {
		return nil, fmt.Errorf("copcsrc: unknown statistic %d", opts.Stat)
	}
	if opts.Radius < 0 || math.IsNaN(opts.Radius) || math.IsInf(opts.Radius, 0) {
		return nil, fmt.Errorf("copcsrc: radius %v", opts.Radius)
	}
	if opts.Resolution < 0 || math.IsNaN(opts.Resolution) || math.IsInf(opts.Resolution, 0) {
		return nil, fmt.Errorf("copcsrc: resolution %v", opts.Resolution)
	}
	crs := opts.CRS
	if crs == nil {
		wkt := f.CRS()
		if wkt == "" {
			return nil, errors.New("copcsrc: the file has no coordinate reference system")
		}
		var err error
		if crs, err = geozarr.ParseWKT(wkt); err != nil {
			return nil, fmt.Errorf("copcsrc: %w", err)
		}
	}
	frame := source.FrameOf(crs, crs.VerticalDatum, opts.Frame)
	s := &Source{f: f, opts: *opts, crs: crs, nativeFrame: frame, frame: frame, shift: &source.Shift{}}
	if s.opts.Cache == nil {
		s.opts.Cache = NewCache(DefaultCacheBytes)
	}
	return s, nil
}

// Frame implements utmdb.Source.
func (s *Source) Frame() space.Frame { return s.frame }

// Shift implements utmdb.Shifter: it returns the source with points in the
// grid's frame, and heights in vertical through Options.Geoids.
func (s *Source) Shift(vertical string) (source.Source, error) {
	sh, err := source.NewShift(s.crs, s.nativeFrame, vertical, s.opts.Geoids)
	if err != nil {
		return nil, err
	}
	c := *s
	c.shift = sh
	c.frame = space.Frame{Horizontal: space.WGS84, Vertical: s.nativeFrame.Vertical}
	if vertical != "" {
		c.frame.Vertical = vertical
	}
	return &c, nil
}

// Bounds implements utmdb.Source using the header's extent and any explicit
// influence radius. BoundsAt also accounts for a radius derived from cell size.
func (s *Source) Bounds(ctx context.Context) (space.Box, error) {
	return s.bounds(ctx, s.reach(0))
}

// BoundsAt returns the footprint of the points at the requested grid level.
func (s *Source) BoundsAt(ctx context.Context, level space.Level) (space.Box, error) {
	// Include an exact boundary point in the cell on its far side in bin mode.
	return s.bounds(ctx, s.reach(level.Cell())+1e-5*level.Cell())
}

func (s *Source) reach(cell float64) float64 {
	if s.opts.Bin {
		return 0
	}
	if s.opts.Radius != 0 {
		return s.opts.Radius
	}
	return cell * math.Sqrt2
}

func (s *Source) bounds(ctx context.Context, reach float64) (space.Box, error) {
	if err := ctx.Err(); err != nil {
		return space.Box{}, err
	}
	h := s.f.Header()
	const n = 20
	var b space.Box
	ref, found := 0.0, false
	for i := 0; i <= n; i++ {
		for j := 0; j <= n; j++ {
			if i != 0 && i != n && j != 0 && j != n {
				continue
			}
			x := h.Min[0] + (h.Max[0]-h.Min[0])*float64(i)/n
			y := h.Min[1] + (h.Max[1]-h.Min[1])*float64(j)/n
			lon, lat, err := s.lonLat(x, y)
			if err != nil {
				continue
			}
			if !found {
				ref, found = lon, true
				b = space.Box{West: lon, South: lat, East: lon, North: lat}
			}
			lon = ref + space.WrapLon(lon-ref)
			b.West, b.East = min(b.West, lon), max(b.East, lon)
			b.South, b.North = min(b.South, lat), max(b.North, lat)
		}
	}
	if !found {
		return b, fmt.Errorf("copcsrc: the file's extent is outside its CRS's domain")
	}
	if reach > 0 {
		// A conservative conversion to geographic degrees at the most poleward
		// latitude. The allowance includes the minimum grid projection scale.
		const metresPerDegree = 110_000
		dlat := reach / metresPerDegree
		b.South, b.North = max(-90, b.South-dlat), min(90, b.North+dlat)
		lat := max(math.Abs(b.South), math.Abs(b.North))
		if lat >= 90 {
			b.West, b.East = -180, 180
			return b, nil
		}
		dlon := reach / (metresPerDegree * math.Cos(lat*math.Pi/180))
		b.West, b.East = b.West-dlon, b.East+dlon
	}
	if b.East-b.West >= 360 {
		b.West, b.East = -180, 180
	} else {
		b.West, b.East = space.WrapLon(b.West), space.WrapLon(b.East)
	}
	return b, nil
}

// lonLat returns the longitude and latitude in the grid's frame of a
// position in the file's CRS.
func (s *Source) lonLat(x, y float64) (float64, float64, error) {
	lon, lat, err := s.crs.Inverse(x, y)
	if err != nil {
		return 0, 0, err
	}
	lon, lat, _, err = s.shift.Forward(lon, lat, 0)
	return lon, lat, err
}

// Fill implements utmdb.Source: it grids the points that reach the window's
// cells, node by node.
func (s *Source) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	g := w.Grid()
	c := g.Transform[0]
	reach := s.reach(c)
	q, ok := s.query(g, reach+1)
	if !ok {
		return nil
	}
	nodes, err := s.f.Nodes(ctx, copc.Query{Bounds: q, Resolution: s.opts.Resolution})
	if err != nil || len(nodes) == 0 {
		return err
	}
	var xs, ys, hs []float64 // the points of the node being added, placed
	frame := grid.Frame{OriginX: g.Transform[2], OriginY: g.Transform[5] - float64(g.Rows)*c, Width: g.Cols, Height: g.Rows}
	cells, err := grid.New(grid.Spec{
		Resolution: c, Radius: s.opts.Radius, Bin: s.opts.Bin, Stats: []grid.Stat{s.opts.Stat}, Frame: &frame,
		Position: func(_ *las.Points, i int) (float64, float64) { return xs[i], ys[i] },
		Value:    func(_ *las.Points, i int) float64 { return hs[i] },
	})
	if err != nil {
		return err
	}
	for _, e := range nodes {
		p, err := s.opts.Cache.read(ctx, s.f, e, las.XYZ|s.opts.Fields)
		if err != nil {
			return err
		}
		xs, ys, hs, err = s.place(ctx, p, q, g.CRS, xs, ys, hs)
		if err != nil {
			return fmt.Errorf("copcsrc: node %v: %w", e.Key, err)
		}
		if err := cells.Add(ctx, p); err != nil {
			return err
		}
	}
	cells.Finish()
	var values []float64
	switch s.opts.Stat {
	case grid.Min:
		values = cells.Min
	case grid.Max:
		values = cells.Max
	case grid.Mean:
		values = cells.Mean
	}
	for i, n := range cells.Count {
		if n == 0 {
			continue
		}
		if values != nil {
			dst[i] = values[i]
		} else {
			dst[i] = float64(n)
		}
		valid[i] = true
	}
	return nil
}

// place returns the positions in a zone's CRS and the shifted heights of
// some points: NaN for a point outside the query or left out by Keep.
func (s *Source) place(ctx context.Context, p *las.Points, q las.Bounds, zone *geozarr.CRS, xs, ys, hs []float64) ([]float64, []float64, []float64, error) {
	n := p.Len()
	if cap(xs) < n {
		xs, ys, hs = make([]float64, n), make([]float64, n), make([]float64, n)
	}
	xs, ys, hs = xs[:n], ys[:n], hs[:n]
	for i := range n {
		if i%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, err
			}
		}
		xs[i], ys[i], hs[i] = math.NaN(), math.NaN(), math.NaN()
		// Rounded as copc-go's grid reads coordinates.
		x := math.FMA(float64(p.X[i]), p.Scale[0], p.Offset[0])
		y := math.FMA(float64(p.Y[i]), p.Scale[1], p.Offset[1])
		z := math.FMA(float64(p.Z[i]), p.Scale[2], p.Offset[2])
		if !q.Contains(x, y, z) || (s.opts.Keep != nil && !s.opts.Keep(p, i)) {
			continue
		}
		lon, lat, err := s.crs.Inverse(x, y)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("point %d: %w", i, err)
		}
		lon, lat, h, err := s.shift.Forward(lon, lat, z)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("point %d: %w", i, err)
		}
		if xs[i], ys[i], err = zone.Forward(lon, lat); err != nil {
			return nil, nil, nil, fmt.Errorf("point %d: %w", i, err)
		}
		hs[i] = h
	}
	return xs, ys, hs, nil
}

// query returns the box, in the file's CRS, of the points that reach a
// window's cells: those within reach (metres) of it.
func (s *Source) query(g space.Grid, reach float64) (las.Bounds, bool) {
	const n = 8
	x0, y1 := g.Transform[2]-reach, g.Transform[5]+reach
	w, h := float64(g.Cols)*g.Transform[0]+2*reach, float64(g.Rows)*g.Transform[0]+2*reach
	b := las.Bounds{MinX: math.Inf(1), MinY: math.Inf(1), MinZ: -math.MaxFloat64, MaxX: math.Inf(-1), MaxY: math.Inf(-1), MaxZ: math.MaxFloat64}
	for i := 0; i <= n; i++ {
		for j := 0; j <= n; j++ {
			if i != 0 && i != n && j != 0 && j != n {
				continue
			}
			lon, lat, err := g.CRS.Inverse(x0+w*float64(i)/n, y1-h*float64(j)/n)
			if err != nil {
				continue
			}
			if lon, lat, err = s.shift.Inverse(lon, lat); err != nil {
				continue
			}
			x, y, err := s.crs.Forward(lon, lat)
			if err != nil {
				continue
			}
			b.MinX, b.MaxX = min(b.MinX, x), max(b.MaxX, x)
			b.MinY, b.MaxY = min(b.MinY, y), max(b.MaxY, y)
		}
	}
	if b.MinX > b.MaxX {
		return b, false
	}
	// The window's edges bend between the samples.
	pad := 0.01 * max(b.MaxX-b.MinX, b.MaxY-b.MinY)
	b.MinX, b.MinY, b.MaxX, b.MaxY = b.MinX-pad, b.MinY-pad, b.MaxX+pad, b.MaxY+pad
	return b, true
}
