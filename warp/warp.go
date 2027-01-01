// Package warp samples a georeferenced raster onto a grid: nearest, bilinear
// and mode, supersampled where the raster is finer than the grid's cells.
// Each grid cell is sampled from the raster directly, so nothing is resampled
// twice.
package warp

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/space"
)

// A Kernel is how a grid cell is computed from raster cells.
type Kernel int

const (
	// Bilinear interpolates between the four nearest raster cell centres.
	// A sample is no-data when less than half its weight is valid.
	Bilinear Kernel = iota
	// Nearest takes the raster cell at the grid cell's centre.
	Nearest
	// Mode takes the commonest raster cell under the grid cell, for classes.
	Mode
)

// maxSubsamples bounds the sub-samples per axis where a raster is finer than a
// grid cell.
const maxSubsamples = 8

// MaxReadCells is the most raster cells a Fill reads unless the Raster says.
const MaxReadCells = 1 << 26

// ErrTooLarge means a grid cell block needs more raster cells than the limit.
var ErrTooLarge = errors.New("warp: too many raster cells for one read")

// A Raster is what Fill samples.
type Raster struct {
	// Grid is the raster's lattice. In longitude and latitude it can start at
	// any meridian, and a global raster's last column can repeat its first.
	Grid space.Grid
	// Read returns a block of raster cells, row-major, NaN where there is no
	// data. It must be safe for concurrent use.
	Read func(ctx context.Context, row, col, rows, cols int) ([]float64, error)
	// MaxCells limits one read: MaxReadCells if zero.
	MaxCells int
	// Shift, if set, takes a longitude and latitude in the grid's frame to
	// the raster's datum: a datum shift. Without it, the two are taken to be
	// the same, as PROJ's ballpark transformations take them.
	Shift func(lon, lat float64) (float64, float64, bool)
}

// Fill samples r at the cell centres of g. It sets dst and valid where the
// raster has an answer, and leaves other cells alone. A nil mask means every
// cell; otherwise cells it clears are skipped.
func Fill(ctx context.Context, r *Raster, k Kernel, g space.Grid, mask []bool, dst []float64, valid []bool) error {
	if g.Rows == 0 || g.Cols == 0 {
		return nil
	}
	f, err := newMapping(r, g)
	if err != nil {
		return err
	}
	// How raster position changes along the grid's columns and rows sets the
	// mesh's tolerance and the sub-samples. It can vary wildly: over a pole a
	// lat/lon raster's longitude turns through 360° in one cell. So the
	// tolerance comes from the smallest change seen, which is the strictest.
	d, lo, hi, ok := f.probe()
	if !ok {
		return nil // no probed cell is in the raster's domain
	}
	if k == Bilinear && d.aligned(f, g) {
		k = Nearest // pixels coincide: copy them, with no interpolation noise
	}
	m := space.NewMesh(g.Rows, g.Cols, f.step, 5e-4*lo, f.at)

	umin, umax, vmin, vmax, ok := f.reach(m, mask, hi)
	if !ok {
		return nil
	}
	b, err := readBlock(ctx, r, f, umin, umax, vmin, vmax)
	if err != nil {
		return err
	}
	if b == nil {
		return nil
	}

	exact := m.Exact()
	nx, ny := d.subsamples()
	var modes []float64
	var l *lattice // of exact positions, where the mesh gave up
	if exact {
		l = newLattice(f)
	}
	for row := range g.Rows {
		if exact {
			l.move(row)
		}
		for col := range g.Cols {
			i := row*g.Cols + col
			if mask != nil && !mask[i] {
				continue
			}
			var u, v float64
			var ok bool
			if exact {
				c := l.node(1, 2*col+1)
				u, v, ok = c.u, c.v, c.ok
			} else {
				u, v, ok = m.At(row, col)
			}
			if !ok {
				continue
			}
			if k == Nearest {
				if val := b.nearest(u, v); !math.IsNaN(val) {
					dst[i], valid[i] = val, true
				}
				continue
			}
			cx, cy := nx, ny
			if exact {
				if ld, ok := l.derivs(col); ok {
					cx, cy = ld.subsamples()
				} else {
					cx, cy = 1, 1
				}
			}
			if k == Bilinear && cx == 1 && cy == 1 {
				if val, ok := b.bilinear(u, v); ok {
					dst[i], valid[i] = val, true
				}
				continue
			}
			// A sub-sample's position, a fraction of a cell from the centre: from
			// the mesh's smooth mapping, or where the mesh gave up, from the exact
			// positions around the cell if it is smooth between them.
			smooth := exact && l.smooth(col)
			at := func(ax, by float64) (float64, float64, bool) {
				switch {
				case smooth:
					u, v := l.inside(col, ax+0.5, by+0.5)
					return u, v, true
				case exact:
					return f.pos(float64(col)+0.5+ax, float64(row)+0.5+by)
				}
				return u + ax*d.uc + by*d.ur, v + ax*d.vc + by*d.vr, true
			}
			sum, n := 0.0, 0
			modes = modes[:0]
			for j := range cy {
				by := (float64(j)+0.5)/float64(cy) - 0.5
				for h := range cx {
					su, sv, ok := at((float64(h)+0.5)/float64(cx)-0.5, by)
					if !ok {
						continue
					}
					if k == Bilinear {
						if val, ok := b.bilinear(su, sv); ok {
							sum += val
							n++
						}
					} else if val := b.nearest(su, sv); !math.IsNaN(val) {
						modes = append(modes, val)
						n++
					}
				}
			}
			if n == 0 || 2*n < cx*cy {
				continue
			}
			if k == Bilinear {
				dst[i], valid[i] = sum/float64(n), true
			} else {
				dst[i], valid[i] = commonest(modes), true
			}
		}
	}
	return nil
}

// A lattice holds the exact raster positions at the corners, the middles of the
// sides and the centres of a row of grid cells. Neighbouring cells share them, so
// each takes four, and one more to tell whether the mapping is smooth inside it.
type lattice struct {
	f     *mapping
	row   int
	lines [3][]latticeNode // the top of the cells, their middle and their bottom
}

// A latticeNode is one of the positions, which are half a cell apart.
type latticeNode struct {
	u, v      float64
	known, ok bool
}

func newLattice(f *mapping) *lattice {
	l := &lattice{f: f}
	for i := range l.lines {
		l.lines[i] = make([]latticeNode, 2*f.g.Cols+1)
	}
	return l
}

// move goes to a row of cells, which is the first one or follows the last.
func (l *lattice) move(row int) {
	l.row = row
	l.lines[0], l.lines[2] = l.lines[2], l.lines[0]
	clear(l.lines[1])
	clear(l.lines[2])
}

// node returns the position half a cell times k to the right of the grid's edge.
func (l *lattice) node(line, k int) *latticeNode {
	n := &l.lines[line][k]
	if !n.known {
		n.u, n.v, n.ok = l.f.pos(float64(k)/2, float64(l.row)+float64(line)/2)
		n.known = true
	}
	return n
}

// derivs returns the derivatives at a cell's centre, as derivsAt does.
func (l *lattice) derivs(col int) (derivs, bool) {
	w, e, n, s := l.node(1, 2*col), l.node(1, 2*col+2), l.node(0, 2*col+1), l.node(2, 2*col+1)
	return derivs{e.u - w.u, e.v - w.v, s.u - n.u, s.v - n.v}, w.ok && e.ok && n.ok && s.ok
}

// smooth reports whether inside gives the positions in a cell. One more exact
// position tells, which may be off by a thousandth of a raster cell. Over a pole,
// and where the longitude jumps, it is off by far more.
func (l *lattice) smooth(col int) bool {
	for line := range l.lines {
		for k := range 3 {
			if !l.node(line, 2*col+k).ok {
				return false
			}
		}
	}
	u, v, ok := l.f.pos(float64(col)+0.25, float64(l.row)+0.25)
	iu, iv := l.inside(col, 0.25, 0.25)
	return ok && math.Abs(iu-u) <= 1e-3 && math.Abs(iv-v) <= 1e-3
}

// inside interpolates biquadratically between the nine nodes of a cell, at a
// fraction of the way across it and down.
func (l *lattice) inside(col int, tx, ty float64) (u, v float64) {
	wx := [3]float64{(2*tx - 1) * (tx - 1), 4 * tx * (1 - tx), tx * (2*tx - 1)}
	wy := [3]float64{(2*ty - 1) * (ty - 1), 4 * ty * (1 - ty), ty * (2*ty - 1)}
	for line, w := range wy {
		n := l.lines[line][2*col:][:3]
		u += w * (n[0].u*wx[0] + n[1].u*wx[1] + n[2].u*wx[2])
		v += w * (n[0].v*wx[0] + n[1].v*wx[1] + n[2].v*wx[2])
	}
	return u, v
}

// commonest returns the commonest value, the smallest on a tie.
func commonest(v []float64) float64 {
	slices.Sort(v)
	best, bestN := v[0], 0
	for i := 0; i < len(v); {
		j := i
		for j < len(v) && v[j] == v[i] {
			j++
		}
		if j-i > bestN {
			best, bestN = v[i], j-i
		}
		i = j
	}
	return best
}

// mapping takes a grid cell to fractional raster position, with raster cell
// centres on integers (u along columns, v along rows).
type mapping struct {
	r       *Raster
	g       space.Grid
	inv     [6]float64
	lonlat  bool    // the raster has longitude and latitude coordinates
	lonRef  float64 // the grid centre's longitude
	lonBase float64 // the same longitude, near the raster's
	period  int     // raster columns per 360°, 0 if longitude isn't along them
	rest    float64 // what 360° have more than period, if they aren't whole columns
	step    int
	sameCRS bool
}

func newMapping(r *Raster, g space.Grid) (*mapping, error) {
	inv, err := invert(r.Grid.Transform)
	if err != nil {
		return nil, err
	}
	f := &mapping{r: r, g: g, inv: inv, lonlat: r.Grid.CRS.IsGeographic()}
	x0, y0 := g.Centre(0, 0)
	x1, y1 := g.Centre(g.Rows-1, g.Cols-1)
	cell := 1.0
	if g.Rows > 1 || g.Cols > 1 {
		cell = math.Hypot(x1-x0, y1-y0) / math.Hypot(float64(g.Rows-1), float64(g.Cols-1))
	}
	if g.CRS.IsGeographic() {
		cell *= 111_000
	}
	f.step = min(max(int(2000/cell), 1), 32)
	if f.lonlat {
		cx, cy := g.Centre(g.Rows/2, g.Cols/2)
		if lon, _, err := g.CRS.Inverse(cx, cy); err == nil {
			f.lonRef = lon
		}
		// Bring the grid's longitudes near the raster's middle, which may run
		// from 0 to 360, or past 180.
		mx, _ := r.Grid.Transform.Apply(float64(r.Grid.Cols)/2, float64(r.Grid.Rows)/2)
		f.lonBase = mx + space.WrapLon(f.lonRef-mx)
		// A full turn to the east is this many columns further on, in the same row.
		if turn := 360 * math.Abs(inv[0]); turn < 1<<53 && 360*math.Abs(inv[3]) < 0.5 {
			f.period = int(math.Round(turn))
			// Less than a thousandth of a column comes from rounding.
			if rest := turn - math.Round(turn); math.Abs(rest) > 1e-3 {
				f.rest = rest
			}
		}
	}
	return f, nil
}

func (f *mapping) at(row, col int) (u, v float64, ok bool) {
	return f.pos(float64(col)+0.5, float64(row)+0.5)
}

// pos maps a fractional grid position, with cell corners on integers.
func (f *mapping) pos(col, row float64) (u, v float64, ok bool) {
	x, y := f.g.Transform.Apply(col, row)
	lon, lat, err := f.g.CRS.Inverse(x, y)
	if err != nil {
		return 0, 0, false
	}
	if f.r.Shift != nil {
		if lon, lat, ok = f.r.Shift(lon, lat); !ok {
			return 0, 0, false
		}
	}
	var sx, sy float64
	if f.lonlat {
		sx, sy = f.lonBase+space.WrapLon(lon-f.lonRef), lat
	} else if sx, sy, err = f.r.Grid.CRS.Forward(lon, lat); err != nil {
		return 0, 0, false
	}
	c, r := f.inv[0]*sx+f.inv[1]*sy+f.inv[2], f.inv[3]*sx+f.inv[4]*sy+f.inv[5]
	// A pole is infinitely far from a raster on the other one's stereographic
	// projection. A position that far off is no position: it doesn't fit an int.
	const far = 1 << 53
	return c - 0.5, r - 0.5, math.Abs(c) < far && math.Abs(r) < far
}

// pastEdge moves a position past the raster's edges to the columns that a block
// has there. They are whole periods away from the raster's own, and a turn is
// rest more than a period.
func (f *mapping) pastEdge(u float64) float64 {
	last := float64(f.r.Grid.Cols - 1)
	if f.r.Grid.Cols < f.period {
		// From the middle of the gap on, the raster's other end is nearer.
		switch half := (float64(f.period) + f.rest - last) / 2; {
		case u > last+half:
			return u - f.rest
		case u < -half:
			return u + f.rest
		}
		return u
	}
	// The raster closes: its last column and its first are 1 + rest apart.
	switch step := 1 + f.rest; {
	case u > last+step:
		return u - f.rest
	case u > last:
		return last + (u-last)/step
	case u < -step:
		return u + f.rest
	case u < 0:
		return u / step
	}
	return u
}

// reach returns the range of raster positions that a kernel touches, for the
// cells of the mask or for all of them. hi is the largest scale that was probed.
func (f *mapping) reach(m *space.Mesh, mask []bool, hi float64) (umin, umax, vmin, vmax float64, ok bool) {
	// At a pole the samples of a cell take every longitude, so what holds below
	// for a mask doesn't hold for a raster in longitude and latitude.
	if f.lonlat || !slices.Contains(mask, false) {
		umin, umax, vmin, vmax, ok = m.Range(f.g.Rows, f.g.Cols, 16)
		pad := 2 + hi
		if m.Exact() {
			// Range only saw every 16th cell, and the mapping can bend between them.
			pad += 16 * hi
		}
		return umin - pad, umax + pad, vmin - pad, vmax + pad, ok
	}
	// The cells that the mask leaves out can lie anywhere: in a mosaic they
	// belong to other zones. So look at each of its own cells instead.
	in := func(row, col int) bool {
		return row >= 0 && col >= 0 && row < f.g.Rows && col < f.g.Cols && mask[row*f.g.Cols+col]
	}
	if m.Exact() {
		hi = 0 // of these cells, not of the probed ones
	}
	umin, vmin = math.Inf(1), math.Inf(1)
	umax, vmax = math.Inf(-1), math.Inf(-1)
	for row := range f.g.Rows {
		for col := range f.g.Cols {
			if !in(row, col) {
				continue
			}
			u, v, good := m.At(row, col)
			if !good {
				continue
			}
			umin, umax = min(umin, u), max(umax, u)
			vmin, vmax = min(vmin, v), max(vmax, v)
			ok = true
			// The samples of a cell inside the mask lie between its neighbours'
			// centres. Those of a cell at the mask's edge can lie outside.
			if m.Exact() && !(in(row-1, col) && in(row+1, col) && in(row, col-1) && in(row, col+1)) {
				if d, good := f.derivsAt(float64(col)+0.5, float64(row)+0.5); good {
					hi = max(hi, d.scale())
				}
			}
		}
	}
	pad := 2 + hi
	return umin - pad, umax + pad, vmin - pad, vmax + pad, ok
}

// derivs are the raster's change in position per grid cell.
type derivs struct{ uc, vc, ur, vr float64 }

// derivsAt returns the derivatives at a fractional grid position.
func (f *mapping) derivsAt(col, row float64) (derivs, bool) {
	u0, v0, ok0 := f.pos(col-0.5, row)
	u1, v1, ok1 := f.pos(col+0.5, row)
	u2, v2, ok2 := f.pos(col, row-0.5)
	u3, v3, ok3 := f.pos(col, row+0.5)
	return derivs{u1 - u0, v1 - v0, u3 - u2, v3 - v2}, ok0 && ok1 && ok2 && ok3
}

func (d derivs) scale() float64 {
	return max(math.Abs(d.uc), math.Abs(d.vc), math.Abs(d.ur), math.Abs(d.vr))
}

// subsamples returns enough sub-samples per axis that each is no wider than a
// raster cell.
func (d derivs) subsamples() (nx, ny int) {
	nx = int(math.Ceil(max(math.Abs(d.uc), math.Abs(d.vc)) - 1e-6))
	ny = int(math.Ceil(max(math.Abs(d.ur), math.Abs(d.vr)) - 1e-6))
	return min(max(nx, 1), maxSubsamples), min(max(ny, 1), maxSubsamples)
}

// probe returns the derivatives near the grid's centre, and the smallest and
// largest scale at a few cells that map.
func (f *mapping) probe() (d derivs, lo, hi float64, ok bool) {
	lo = math.Inf(1)
	for _, p := range [][2]int{{2, 2}, {1, 1}, {1, 3}, {3, 1}, {3, 3}, {0, 0}, {0, 4}, {4, 0}, {4, 4}} {
		r, c := float64((f.g.Rows-1)*p[0]/4)+0.5, float64((f.g.Cols-1)*p[1]/4)+0.5
		pd, good := f.derivsAt(c, r)
		if !good {
			continue
		}
		if !ok {
			d, ok = pd, true
		}
		lo, hi = min(lo, pd.scale()), max(hi, pd.scale())
	}
	return d, max(lo, 1e-9), hi, ok
}

// aligned reports whether grid cells coincide with raster cells: the same size,
// and raster positions on whole cells at the grid's corners and centre.
func (d derivs) aligned(f *mapping, g space.Grid) bool {
	const eps = 1e-6
	if math.Abs(math.Abs(d.uc)-1) > eps || math.Abs(math.Abs(d.vr)-1) > eps || math.Abs(d.ur) > eps || math.Abs(d.vc) > eps {
		return false
	}
	for _, p := range [][2]int{{0, 0}, {0, g.Cols - 1}, {g.Rows - 1, 0}, {g.Rows - 1, g.Cols - 1}, {g.Rows / 2, g.Cols / 2}} {
		u, v, ok := f.at(p[0], p[1])
		if !ok || math.Abs(u-math.Round(u)) > 1e-4 || math.Abs(v-math.Round(v)) > 1e-4 {
			return false
		}
	}
	return true
}

func invert(t geozarr.Affine) ([6]float64, error) {
	det := t[0]*t[4] - t[1]*t[3]
	if det == 0 {
		return [6]float64{}, fmt.Errorf("warp: singular transform %v", t)
	}
	a, b, d, e := t[4]/det, -t[1]/det, -t[3]/det, t[0]/det
	return [6]float64{a, b, -(a*t[2] + b*t[5]), d, e, -(d*t[2] + e*t[5])}, nil
}

// block holds the raster cells a Fill needs.
type block struct {
	f          *mapping
	row, col   int
	rows, cols int
	period     int // set when the block holds every column of the raster
	data       []float64
}

// readBlock reads the raster cells in a range of positions. A longitude is also
// a column a full turn further on, so a range that goes past one edge of a
// global raster goes on at the other. The raster can lack a few columns of the
// turn, which hold no data. It can also have more than a turn: in a
// grid-registered one the last column repeats the first.
func readBlock(ctx context.Context, r *Raster, f *mapping, umin, umax, vmin, vmax float64) (*block, error) {
	row0 := max(int(math.Floor(vmin)), 0)
	row1 := min(int(math.Ceil(vmax))+1, r.Grid.Rows)
	col0, col1 := int(math.Floor(umin)), int(math.Ceil(umax))+1
	cols, period := r.Grid.Cols, 0
	switch {
	case f.period == 0 || cols < f.period && col0 >= cols-f.period && col1 <= f.period:
		// No column a turn away is in the range.
		col0, col1 = max(col0, 0), min(col1, cols)
	case col1-col0 >= min(cols, f.period):
		col0, col1, period = 0, cols, f.period
	}
	if row0 >= row1 || col0 >= col1 {
		return nil, nil
	}
	limit := r.MaxCells
	if limit == 0 {
		limit = MaxReadCells
	}
	b := &block{f: f, row: row0, col: col0, rows: row1 - row0, cols: col1 - col0, period: period}
	if b.rows*b.cols > limit {
		return nil, fmt.Errorf("%w: %d × %d", ErrTooLarge, b.rows, b.cols)
	}
	if col0 >= 0 && col1 <= cols {
		data, err := r.Read(ctx, row0, col0, b.rows, b.cols)
		if err != nil {
			return nil, err
		}
		b.data = data
		return b, nil
	}
	// Past an edge: a read on each side of it. Columns that the raster has are
	// read as they are, also where one repeats another.
	b.data = make([]float64, b.rows*b.cols)
	for i := range b.data {
		b.data[i] = math.NaN()
	}
	for c := 0; c < b.cols; {
		start, n := col0+c, b.cols-c
		if start < 0 {
			n = min(n, -start)
		}
		if start < 0 || start >= cols {
			start = mod(start, f.period)
		}
		if start >= cols { // columns that the raster lacks
			c += min(n, f.period-start)
			continue
		}
		n = min(n, cols-start)
		data, err := r.Read(ctx, row0, start, b.rows, n)
		if err != nil {
			return nil, err
		}
		for i := range b.rows {
			copy(b.data[i*b.cols+c:i*b.cols+c+n], data[i*n:(i+1)*n])
		}
		c += n
	}
	return b, nil
}

func mod(a, n int) int {
	a %= n
	if a < 0 {
		a += n
	}
	return a
}

// at returns a raster cell, NaN outside the block.
func (b *block) at(row, col int) float64 {
	r, c := row-b.row, col-b.col
	if b.period > 0 && (c < 0 || c >= b.cols) {
		c = mod(c, b.period)
	}
	if r < 0 || c < 0 || r >= b.rows || c >= b.cols {
		return math.NaN()
	}
	return b.data[r*b.cols+c]
}

// nearest returns the raster cell that holds a position.
func (b *block) nearest(u, v float64) float64 {
	if b.f.rest != 0 {
		u = b.f.pastEdge(u)
	}
	return b.at(int(math.Floor(v+0.5)), int(math.Floor(u+0.5)))
}

// bilinear interpolates at a fractional position. A sample with less than half
// its weight valid is no-data, so a raster's area reaches its outer edge.
func (b *block) bilinear(u, v float64) (float64, bool) {
	if b.f.rest != 0 {
		u = b.f.pastEdge(u)
	}
	fu, fv := math.Floor(u), math.Floor(v)
	c, r := int(fu), int(fv)
	fx, fy := u-fu, v-fv
	// The conversions keep the compiler from joining a product with the addition
	// that it is used in, as it does on arm64, where the two ways below would
	// otherwise differ in the last bit.
	w00, w01 := float64((1-fx)*(1-fy)), float64(fx*(1-fy))
	w10, w11 := float64((1-fx)*fy), float64(fx*fy)
	// Nearly every sample has four valid cells in the block. This adds them up in
	// the same order as below, so the result is the same to the bit.
	if i, j := r-b.row, c-b.col; i >= 0 && j >= 0 && i+1 < b.rows && j+1 < b.cols {
		k := i*b.cols + j
		top, bottom := b.data[k:k+2], b.data[k+b.cols:k+b.cols+2]
		sum := 0.0 // so that zeros do not add up to -0
		sum += top[0] * w00
		sum += top[1] * w01
		sum += bottom[0] * w10
		sum += bottom[1] * w11
		if !math.IsNaN(sum) {
			return sum / (w00 + w01 + w10 + w11), true
		}
	}
	sum, weight := 0.0, 0.0
	add := func(row, col int, w float64) {
		if w == 0 {
			return
		}
		if s := b.at(row, col); !math.IsNaN(s) {
			sum += s * w
			weight += w
		}
	}
	add(r, c, w00)
	add(r, c+1, w01)
	add(r+1, c, w10)
	add(r+1, c+1, w11)
	if weight < 0.5 {
		return 0, false
	}
	return sum / weight, true
}
