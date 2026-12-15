package space

import (
	"fmt"
	"iter"
	"math"

	geozarr "github.com/solomonsealed/geozarr-go"
)

// A Layout is the array of one level of one zone. Cells are edge-registered.
// Row 0 is the northern edge of the extent and rows count south. Column 0 is
// the western edge. All arithmetic is in decimetres.
type Layout struct {
	Zone  Zone
	Level Level
}

func (l Layout) extentDM() (x0, y0, x1, y1 int64) {
	x0, y0, x1, y1 = l.Zone.Extent()
	return x0 * 10, y0 * 10, x1 * 10, y1 * 10
}

// Shape returns the array's rows and columns.
func (l Layout) Shape() (rows, cols uint64) {
	x0, y0, x1, y1 := l.extentDM()
	c := int64(l.Level)
	return uint64((y1 - y0) / c), uint64((x1 - x0) / c)
}

// XEdge returns the easting of the western edge of col.
func (l Layout) XEdge(col uint64) float64 {
	x0, _, _, _ := l.extentDM()
	return float64(x0+int64(col)*int64(l.Level)) / 10
}

// YEdge returns the northing of the northern edge of row.
func (l Layout) YEdge(row uint64) float64 {
	_, _, _, y1 := l.extentDM()
	return float64(y1-int64(row)*int64(l.Level)) / 10
}

// CellCentre returns the coordinates of a cell's centre.
func (l Layout) CellCentre(row, col uint64) (x, y float64) {
	h := l.Level.Cell() / 2
	return l.XEdge(col) + h, l.YEdge(row) - h
}

// CellOf returns the cell holding a point, if it is inside the extent.
func (l Layout) CellOf(x, y float64) (row, col uint64, ok bool) {
	c := l.Level.Cell()
	fc := math.Floor((x - l.XEdge(0)) / c)
	fr := math.Floor((l.YEdge(0) - y) / c)
	rows, cols := l.Shape()
	if fc < 0 || fr < 0 || uint64(fr) >= rows || uint64(fc) >= cols {
		return 0, 0, false
	}
	return uint64(fr), uint64(fc), true
}

// Transform returns the array's affine transform, from grid position to
// coordinates.
func (l Layout) Transform() geozarr.Affine {
	c := l.Level.Cell()
	return geozarr.Affine{c, 0, l.XEdge(0), 0, -c, l.YEdge(0)}
}

// CellArea returns a cell's area on the ground in square metres, from the
// scale factor at its centre.
func (l Layout) CellArea(row, col uint64) (float64, error) {
	x, y := l.CellCentre(row, col)
	k, err := l.Zone.ScaleAt(x, y)
	if err != nil {
		return 0, err
	}
	side := l.Level.Cell() / k
	return side * side, nil
}

// SquareName returns the name of the 100 km square holding a point, such as
// 10:e4n54.
func SquareName(z Zone, x, y float64) string {
	e := int64(math.Floor(x / SquareM))
	n := int64(math.Floor(y / SquareM))
	return fmt.Sprintf("%s:e%dn%d", z, e, n)
}

// A Window is a block of cells of one level of one zone.
type Window struct {
	Zone       Zone
	Level      Level
	Row, Col   uint64
	Rows, Cols uint64
}

// Layout returns the window's array.
func (w Window) Layout() Layout { return Layout{w.Zone, w.Level} }

// Len returns the number of cells.
func (w Window) Len() int { return int(w.Rows * w.Cols) }

// Grid returns the window as a georeferenced lattice.
func (w Window) Grid() Grid {
	l := w.Layout()
	c := w.Level.Cell()
	return Grid{
		CRS:       w.Zone.CRS(),
		Transform: geozarr.Affine{c, 0, l.XEdge(w.Col), 0, -c, l.YEdge(w.Row)},
		Rows:      int(w.Rows),
		Cols:      int(w.Cols),
	}
}

// Chunks splits the window at the edges of chunks of the given size in cells.
func (w Window) Chunks(size uint64) iter.Seq[Window] {
	return func(yield func(Window) bool) {
		for r := w.Row; r < w.Row+w.Rows; {
			rEnd := min((r/size+1)*size, w.Row+w.Rows)
			for c := w.Col; c < w.Col+w.Cols; {
				cEnd := min((c/size+1)*size, w.Col+w.Cols)
				if !yield(Window{w.Zone, w.Level, r, c, rEnd - r, cEnd - c}) {
					return
				}
				c = cEnd
			}
			r = rEnd
		}
	}
}

// Chunk returns the in-bounds chunk of the given size holding the window's
// first cell.
func (w Window) Chunk(size uint64) Window {
	rows, cols := w.Layout().Shape()
	r, c := w.Row/size*size, w.Col/size*size
	return Window{w.Zone, w.Level, r, c, min(size, rows-r), min(size, cols-c)}
}

// meshStep is the first node spacing in cells: at most about 2 km on the ground.
func meshStep(l Level) int { return min(max(int(2000/l.Cell()), 1), 32) }

// Held reports whether the zone holds all of the window's cells, none of them,
// or some (both false), from a few exact points and how far they lie from the
// edge of what the zone holds.
func (w Window) Held() (all, none bool) {
	if w.Rows == 0 || w.Cols == 0 {
		return false, true
	}
	g := w.Grid()
	const n = 8
	margin := 1.1 * w.Level.Cell() * float64(max(w.Rows, w.Cols)) / n
	lo, hi := math.Inf(1), math.Inf(-1)
	for i := 0; i <= n; i++ {
		for j := 0; j <= n; j++ {
			x, y := g.Centre((g.Rows-1)*i/n, (g.Cols-1)*j/n)
			lon, lat, err := g.CRS.Inverse(x, y)
			if err != nil {
				return false, false
			}
			e := w.Zone.excess(lon, lat)
			lo, hi = min(lo, e), max(hi, e)
		}
	}
	return hi <= -margin, lo >= margin
}

// ClearUnheld clears the valid flags of cells whose centres the zone doesn't
// hold. Longitudes come from a mesh, within 0.05% of a cell of the exact
// inverse.
func (w Window) ClearUnheld(valid []bool) {
	g := w.Grid()
	z := w.Zone
	tol := 5e-4 * w.Level.Cell() / minMPerDegLat
	m := NewMesh(g.Rows, g.Cols, meshStep(w.Level), tol, func(r, c int) (float64, float64, bool) {
		x, y := g.Centre(r, c)
		lon, lat, err := g.CRS.Inverse(x, y)
		if err != nil {
			return 0, 0, false
		}
		if !z.IsUTM() {
			return 0, lat, true // the caps depend on latitude alone
		}
		return z.LonOffset(lon), lat, true
	})
	cm := z.CentralMeridian()
	for r := range g.Rows {
		for c := range g.Cols {
			i := r*g.Cols + c
			if !valid[i] {
				continue
			}
			off, lat, ok := m.At(r, c)
			valid[i] = ok && z.Holds(cm+off, lat)
		}
	}
}
