package source

import (
	"math"
	"strings"
	"testing"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/space"
)

func gridTile(key string, x, y, dx, dy float64, cols, rows int) mosaicTile {
	return mosaicTile{key: key, raster: &Raster{grid: space.Grid{CRS: space.LonLatCRS(), Transform: geozarr.Affine{dx, 0, x, 0, -dy, y}, Rows: rows, Cols: cols}}}
}

func TestCOGMosaicLattice(t *testing.T) {
	for _, dx := range []float64{1.0 / 3600, 3.0 / 3600} {
		dy := 1.0 / 3600
		// A shared post and a gap both remain in the virtual lattice. Give
		// the eastern tile first to exercise negative relative offsets.
		a := gridTile("east", 24+9*dx, 71, dx, dy, 10, 10)
		b := gridTile("west", 24, 71, dx, dy, 10, 10)
		c := gridTile("north", 24, 71+13*dy, dx, dy, 10, 10)
		m, err := newCOGMosaic([]mosaicTile{a, b, c})
		if err != nil {
			t.Fatal(err)
		}
		if m.grid.Rows != 23 || m.grid.Cols != 19 || m.tiles[0].row != 13 || m.tiles[0].col != 9 ||
			m.tiles[1].col != 0 || m.tiles[2].row != 0 || math.Abs(m.grid.Transform[2]-24) > dx*1e-5 {
			t.Fatalf("incorrect mosaic grid %+v tiles %+v", m.grid, m.tiles)
		}
	}
}

func TestCOGMosaicAntimeridian(t *testing.T) {
	d := 1.0 / 3600
	a := gridTile("west", 180-10*d, 71, d, d, 10, 10)
	b := gridTile("east", -180, 71, d, d, 10, 10)
	m, err := newCOGMosaic([]mosaicTile{a, b})
	if err != nil {
		t.Fatal(err)
	}
	box, err := m.Bounds(t.Context())
	if err != nil || m.grid.Cols != 20 || m.tiles[1].col != 10 || box.West <= box.East {
		t.Fatalf("antimeridian grid %+v, box %+v, err %v", m.grid, box, err)
	}
}

func TestCOGMosaicRefusesMixedOrMisalignedGrid(t *testing.T) {
	d := 1.0 / 3600
	a := gridTile("south", 24, 71, d, d, 10, 10)
	for _, b := range []mosaicTile{
		gridTile("different-band", 24, 71+10*d, 3*d, d, 10, 10),
		gridTile("off-grid", 24+10.5*d, 71, d, d, 10, 10),
	} {
		if _, err := newCOGMosaic([]mosaicTile{a, b}); err == nil || !strings.Contains(err.Error(), b.key) {
			t.Fatalf("accepted %s: %v", b.key, err)
		}
	}
}
