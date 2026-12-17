package source

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"sync"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/space"
)

// Source is utmdb.Source, an alias of the same interface type, so that Shift
// methods here return what utmdb.Shifter asks for.
type Source = interface {
	Bounds(ctx context.Context) (space.Box, error)
	Frame() space.Frame
	Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error
}

// A Geoid relates heights in a vertical datum to ellipsoidal heights:
// h = H + N, where N is the geoid's height above the ellipsoid.
type Geoid struct {
	// Vertical names the vertical datum, as frames name it: "NAVD88", say.
	Vertical string
	// CRS is the geographic CRS of the ellipsoidal heights, with its Datum
	// set: NAD83(2011) for GEOID18. Nil means the grid's frame, WGS 84
	// (G2296), which PROJ takes EGM2008 to be on.
	CRS *geozarr.CRS
	// N gives the geoid's heights: a VerticalShift with Multiplier 1 over
	// its grids, such as GEOID18's us_noaa_g2018u0.tif. Nil if Vertical
	// names ellipsoidal heights.
	N *geozarr.VerticalShift
}

// A Shift takes positions from a source's frame to the grid's, WGS 84
// (G2296) at epoch 2020.0, and heights from the source's vertical datum to a
// layer's, as PROJ transforms between the two compound CRSs: through
// geozarr-go's Transformer, and the geoids' grids.
//
// Positions aren't moved between epochs. NAD83(2011) is fixed to the North
// American plate, so its positions come out at 2020.0, while a source in
// ITRF2014, say, keeps the epoch of its positions. The zero Shift shifts
// nothing.
type Shift struct {
	datum    string               // the source's, if it isn't the grid's
	h        *geozarr.Transformer // from the source's datum, nil if it is the grid's
	from, to *geoidStep           // nil if heights stay as they are
}

// geoidStep is a geoid, and the transformation from its CRS to the grid's
// frame: nil for the grid's frame.
type geoidStep struct {
	Geoid
	t *geozarr.Transformer
}

// gridCRS is longitude and latitude in the grid's frame.
var gridCRS = sync.OnceValue(func() *geozarr.CRS {
	c, err := geozarr.ParseProjString("+proj=longlat +datum=WGS84")
	if err != nil {
		panic(err) // a fixed definition, covered by the tests
	}
	c.Datum = space.Datum
	return c
})

// NewShift returns the shift from a source on crs, in frame f, to the grid's
// frame, with heights in vertical, or as they are if vertical is empty or
// f's. Geoids relate the two vertical datums to ellipsoidal heights. It
// returns an error wrapping geozarr.ErrUnsupported for a datum geozarr-go
// doesn't shift from, and for a vertical datum without a geoid.
func NewShift(crs *geozarr.CRS, f space.Frame, vertical string, geoids []Geoid) (*Shift, error) {
	s := &Shift{}
	if f.Horizontal != space.WGS84 {
		if f.Datum == "" {
			return nil, fmt.Errorf("source: a shift from %q, whose datum isn't known: %w", f.Horizontal, geozarr.ErrUnsupported)
		}
		a, rf := crs.Ellipsoid()
		def := "+proj=longlat +a=" + strconv.FormatFloat(a, 'g', -1, 64)
		if rf != 0 {
			def += " +rf=" + strconv.FormatFloat(rf, 'g', -1, 64)
		} else {
			def += " +b=" + strconv.FormatFloat(a, 'g', -1, 64)
		}
		geo, err := geozarr.ParseProjString(def)
		if err != nil {
			return nil, err
		}
		geo.Datum = f.Datum
		if s.h, err = geozarr.NewTransformer(geo, gridCRS()); err != nil {
			return nil, err
		}
		s.datum = f.Datum
	}
	if vertical == "" || vertical == f.Vertical {
		return s, nil
	}
	if f.Vertical == "" {
		return nil, fmt.Errorf("source: heights to %q from a vertical datum that isn't known: %w", vertical, geozarr.ErrUnsupported)
	}
	var err error
	if s.from, err = findGeoid(geoids, f.Vertical); err != nil {
		return nil, err
	}
	if s.to, err = findGeoid(geoids, vertical); err != nil {
		return nil, err
	}
	return s, nil
}

func findGeoid(geoids []Geoid, vertical string) (*geoidStep, error) {
	for _, g := range geoids {
		if g.Vertical != vertical {
			continue
		}
		s := &geoidStep{Geoid: g}
		if g.CRS != nil {
			if !g.CRS.IsGeographic() {
				return nil, fmt.Errorf("source: the geoid of %q is on a CRS that isn't geographic: %w", vertical, geozarr.ErrUnsupported)
			}
			var err error
			if s.t, err = geozarr.NewTransformer(g.CRS, gridCRS()); err != nil {
				return nil, err
			}
		}
		return s, nil
	}
	return nil, fmt.Errorf("source: heights in %q, without its geoid: %w", vertical, geozarr.ErrUnsupported)
}

// Forward shifts a point from a longitude and latitude in the source's datum
// and a height in its vertical datum to a longitude and latitude in the
// grid's frame and a height in the layer's. With heights through a geoid on
// the source's datum, as GEOID18 is on NAD83(2011), it transforms the point
// as PROJ does from one compound CRS to the other. Otherwise it shifts the
// position at an ellipsoidal height of 0, as PROJ shifts a position without
// a height: a few kilometres up, that moves it by a millimetre or so.
func (s *Shift) Forward(lon, lat, h float64) (float64, float64, float64, error) {
	var err error
	e := 0.0 // the ellipsoidal height in the source's datum, if it is known
	known := s.from != nil && (s.from.CRS == nil && s.h == nil || s.from.CRS != nil && s.from.CRS.Datum == s.datum)
	if known {
		if e, err = s.from.ellipsoidal(lon, lat, h); err != nil {
			return 0, 0, 0, err
		}
	}
	if s.h != nil {
		if lon, lat, e, err = s.h.Transform(lon, lat, e, space.Epoch); err != nil {
			return 0, 0, 0, err
		}
	}
	switch {
	case s.from == nil:
	case known:
		h, err = s.to.height(lon, lat, e)
	default:
		h, err = s.Height(lon, lat, h)
	}
	return lon, lat, h, err
}

// Inverse returns the longitude and latitude in the source's datum of a
// position in the grid's frame, at an ellipsoidal height of 0.
func (s *Shift) Inverse(lon, lat float64) (float64, float64, error) {
	if s.h == nil {
		return lon, lat, nil
	}
	lon, lat, _, err := s.h.Inverse(lon, lat, 0, space.Epoch)
	return lon, lat, err
}

// Height returns a height h in the source's vertical datum as a height in the
// layer's, at a longitude and latitude in the grid's frame. It wraps
// geozarr.ErrOutsideDomain where a geoid has no grid.
func (s *Shift) Height(lon, lat, h float64) (float64, error) {
	if s.from == nil {
		return h, nil
	}
	h, err := s.from.toGrid(lon, lat, h)
	if err != nil {
		return 0, err
	}
	return s.to.height(lon, lat, h)
}

// ellipsoidal returns a height in the geoid's vertical datum as an
// ellipsoidal height on its CRS, at a position on it.
func (g *geoidStep) ellipsoidal(lon, lat, h float64) (float64, error) {
	if g.N == nil {
		return h, nil
	}
	return g.N.Forward(lon, lat, h)
}

// toGrid returns a height in the geoid's vertical datum as an ellipsoidal
// height in the grid's frame, at a position in it.
func (g *geoidStep) toGrid(lon, lat, h float64) (float64, error) {
	var err error
	if g.t != nil {
		if lon, lat, _, err = g.t.Inverse(lon, lat, 0, space.Epoch); err != nil {
			return 0, err
		}
	}
	if h, err = g.ellipsoidal(lon, lat, h); err != nil {
		return 0, err
	}
	if g.t != nil {
		_, _, h, err = g.t.Transform(lon, lat, h, space.Epoch)
	}
	return h, err
}

// height returns an ellipsoidal height in the grid's frame as a height in
// the geoid's vertical datum.
func (g *geoidStep) height(lon, lat, h float64) (float64, error) {
	var err error
	if g.t != nil {
		if lon, lat, h, err = g.t.Inverse(lon, lat, h, space.Epoch); err != nil {
			return 0, err
		}
	}
	if g.N != nil {
		return g.N.Inverse(lon, lat, h)
	}
	return h, nil
}

// widen returns a box in the source's datum grown by the shift at its
// corners and centre, to hold the same positions in the grid's frame.
func (s *Shift) widen(b space.Box) space.Box {
	if s.h == nil {
		return b
	}
	east := b.East
	if b.West > b.East {
		east += 360
	}
	dlon, dlat := 0.0, 0.0
	for _, lon := range []float64{b.West, (b.West + east) / 2, east} {
		for _, lat := range []float64{b.South, (b.South + b.North) / 2, b.North} {
			slon, slat, _, err := s.Forward(lon, lat, 0)
			if err != nil {
				continue
			}
			dlon = max(dlon, math.Abs(space.WrapLon(slon-lon)))
			dlat = max(dlat, math.Abs(slat-lat))
		}
	}
	// Twice the largest shift seen, for its change between the points.
	dlon, dlat = 2*dlon, 2*dlat
	b.South, b.North = max(b.South-dlat, -90), min(b.North+dlat, 90)
	if east-b.West+2*dlon < 360 {
		b.West, b.East = space.WrapLon(b.West-dlon), space.WrapLon(b.East+dlon)
	} else {
		b.West, b.East = -180, 180
	}
	return b
}

// heights shifts the heights of the valid cells of a window's grid. They
// gain the shift of a height of 0, from a mesh of it at the cells' centres:
// the shift of a height h differs from it by h times the change in scale, a
// few micrometres at most. A cell the shift can't reach becomes invalid.
func (s *Shift) heights(g space.Grid, dst []float64, valid []bool) {
	if s.from == nil {
		return
	}
	step := min(max(int(2000/math.Abs(g.Transform[0])), 1), 32)
	m := space.NewMesh(g.Rows, g.Cols, step, 1e-4, func(r, c int) (float64, float64, bool) {
		lon, lat, err := g.CRS.Inverse(g.Centre(r, c))
		if err != nil {
			return 0, 0, false
		}
		d, err := s.Height(lon, lat, 0)
		return d, 0, err == nil
	})
	for i, ok := range valid {
		if !ok {
			continue
		}
		d, _, ok := m.At(i/g.Cols, i%g.Cols)
		if !ok {
			valid[i] = false
			continue
		}
		dst[i] += d
	}
}
