package space

import (
	"math"
	"sync"

	geozarr "github.com/solomonsealed/geozarr-go"
)

// A Grid is a georeferenced lattice: a CRS, the affine transform of its cell
// corners, and its size.
type Grid struct {
	CRS        *geozarr.CRS
	Transform  geozarr.Affine
	Rows, Cols int
}

// Centre returns the coordinates of a cell's centre.
func (g Grid) Centre(r, c int) (x, y float64) {
	return g.Transform.Apply(float64(c)+0.5, float64(r)+0.5)
}

var wgs84CRS = sync.OnceValue(func() *geozarr.CRS {
	c, err := geozarr.CRSFromCode("EPSG:4326")
	if err != nil {
		panic(err) // a built-in code, covered by the tests
	}
	return c
})

// LonLatCRS returns EPSG:4326, the CRS of a Box.
func LonLatCRS() *geozarr.CRS { return wgs84CRS() }

// Bounds returns a box in WGS 84 holding the grid, across the antimeridian
// and over a pole where it reaches them.
func (g Grid) Bounds() (Box, error) {
	x0, y0 := g.Transform.Apply(0, 0)
	x1, y1 := g.Transform.Apply(float64(g.Cols), float64(g.Rows))
	x2, y2 := g.Transform.Apply(float64(g.Cols), 0)
	x3, y3 := g.Transform.Apply(0, float64(g.Rows))
	xmin, xmax := min(x0, x1, x2, x3), max(x0, x1, x2, x3)
	ymin, ymax := min(y0, y1, y2, y3), max(y0, y1, y2, y3)
	w, s, e, n, err := geozarr.TransformBounds(g.CRS, LonLatCRS(), xmin, ymin, xmax, ymax, 21)
	if err != nil {
		return Box{}, err
	}
	return Box{w, s, e, n}, nil
}

// LonLat returns a mesh of the longitude and latitude of the grid's cell
// centres, within 0.05% of a cell of the exact inverse. The mesh interpolates
// longitude from the grid's centre, so it stays smooth across the antimeridian.
func (g Grid) LonLat() *Mesh {
	cx, cy := g.Centre(g.Rows/2, g.Cols/2)
	ref, _, err := g.CRS.Inverse(cx, cy)
	if err != nil {
		ref = 0
	}
	x0, y0 := g.Centre(0, 0)
	x1, y1 := g.Centre(g.Rows-1, g.Cols-1)
	cell := math.Hypot(x1-x0, y1-y0) / math.Hypot(float64(g.Rows-1), float64(g.Cols-1))
	if g.CRS.IsGeographic() {
		cell *= 111_000
	}
	if math.IsNaN(cell) || cell == 0 {
		cell = 1
	}
	return NewMesh(g.Rows, g.Cols, min(max(int(2000/cell), 1), 32), 5e-4*cell/minMPerDegLat, func(r, c int) (float64, float64, bool) {
		x, y := g.Centre(r, c)
		lon, lat, err := g.CRS.Inverse(x, y)
		if err != nil {
			return 0, 0, false
		}
		return ref + WrapLon(lon-ref), lat, true
	})
}

// A Mesh gives two values at every cell of a rows × cols lattice. It evaluates
// a function exactly on a mesh of nodes and interpolates bilinearly between
// them, as GDAL's approximate transformer does. Starting coarse, it halves the
// node spacing until the error at the middle of every mesh cell, where bilinear
// error peaks, is under a tolerance. Where that never holds, or the function
// fails at a node, every cell is exact.
type Mesh struct {
	f      func(r, c int) (u, v float64, ok bool)
	exact  bool
	nr, nc []int
	u, v   []float64
	sr, sc []span
}

// span is a row's or column's node interval and fraction along it.
type span struct {
	i int
	f float64
}

// NewMesh returns a mesh of f, with the first node spacing in cells.
func NewMesh(rows, cols, step int, tol float64, f func(r, c int) (u, v float64, ok bool)) *Mesh {
	for ; step > 1; step /= 2 {
		m := &Mesh{f: f, nr: meshNodes(rows, step), nc: meshNodes(cols, step)}
		if !m.evaluate() {
			break
		}
		if m.worstMidpoint() <= tol {
			m.sr, m.sc = meshSpans(m.nr, rows), meshSpans(m.nc, cols)
			return m
		}
	}
	return &Mesh{f: f, exact: true}
}

func meshNodes(n, step int) []int {
	var v []int
	for i := 0; i < n; i += step {
		v = append(v, i)
	}
	if n > 0 && v[len(v)-1] != n-1 {
		v = append(v, n-1)
	}
	return v
}

func meshSpans(nodes []int, n int) []span {
	s := make([]span, n)
	k := 0
	for p := range s {
		if len(nodes) == 1 {
			continue
		}
		for k+2 < len(nodes) && p > nodes[k+1] {
			k++
		}
		s[p] = span{k, float64(p-nodes[k]) / float64(nodes[k+1]-nodes[k])}
	}
	return s
}

func (m *Mesh) evaluate() bool {
	m.u = make([]float64, len(m.nr)*len(m.nc))
	m.v = make([]float64, len(m.u))
	for i, r := range m.nr {
		for j, c := range m.nc {
			u, v, ok := m.f(r, c)
			if !ok {
				return false
			}
			k := i*len(m.nc) + j
			m.u[k], m.v[k] = u, v
		}
	}
	return true
}

func (m *Mesh) worstMidpoint() float64 {
	worst := 0.0
	w := len(m.nc)
	for i := 0; i+1 < len(m.nr); i++ {
		for j := 0; j+1 < w; j++ {
			r, c := (m.nr[i]+m.nr[i+1])/2, (m.nc[j]+m.nc[j+1])/2
			u, v, ok := m.f(r, c)
			if !ok {
				return math.Inf(1)
			}
			fy := float64(r-m.nr[i]) / float64(m.nr[i+1]-m.nr[i])
			fx := float64(c-m.nc[j]) / float64(m.nc[j+1]-m.nc[j])
			eu := bilinear(m.u, i, j, w, fx, fy) - u
			ev := bilinear(m.v, i, j, w, fx, fy) - v
			worst = max(worst, math.Abs(eu), math.Abs(ev))
		}
	}
	return worst
}

func bilinear(a []float64, i, j, w int, fx, fy float64) float64 {
	top := a[i*w+j]*(1-fx) + a[i*w+j+1]*fx
	bot := a[(i+1)*w+j]*(1-fx) + a[(i+1)*w+j+1]*fx
	return top*(1-fy) + bot*fy
}

// Exact reports whether every cell is evaluated exactly.
func (m *Mesh) Exact() bool { return m.exact }

// At returns the two values at a cell.
func (m *Mesh) At(r, c int) (u, v float64, ok bool) {
	if m.exact {
		return m.f(r, c)
	}
	sr, sc := m.sr[r], m.sc[c]
	w := len(m.nc)
	if len(m.nr) == 1 || w == 1 {
		return m.f(r, c)
	}
	return bilinear(m.u, sr.i, sc.i, w, sc.f, sr.f), bilinear(m.v, sr.i, sc.i, w, sc.f, sr.f), true
}

// Range returns the extremes of the mesh's values over a sampling of the
// lattice, every step cells in exact meshes, for working out which part of a
// source a window needs.
func (m *Mesh) Range(rows, cols, step int) (umin, umax, vmin, vmax float64, ok bool) {
	umin, vmin = math.Inf(1), math.Inf(1)
	umax, vmax = math.Inf(-1), math.Inf(-1)
	add := func(u, v float64) {
		umin, umax = min(umin, u), max(umax, u)
		vmin, vmax = min(vmin, v), max(vmax, v)
		ok = true
	}
	if !m.exact {
		for k := range m.u {
			add(m.u[k], m.v[k])
		}
		return umin, umax, vmin, vmax, ok
	}
	for _, r := range meshNodes(rows, step) {
		for _, c := range meshNodes(cols, step) {
			if u, v, good := m.f(r, c); good {
				add(u, v)
			}
		}
	}
	return umin, umax, vmin, vmax, ok
}
