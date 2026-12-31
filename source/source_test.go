package source

import (
	"math"
	"testing"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

// A raster that goes all the way around covers every longitude. For some
// numbers of columns, such as 8,820 from 0°, their widths add up to a little
// less than 360°.
func TestGlobalBounds(t *testing.T) {
	for _, cols := range []int{720, 8820, 18540, 21600} {
		d := 360 / float64(cols)
		for _, west := range []float64{-180, -180 - d/2, 0, -d / 2} {
			for _, n := range []int{cols, cols + 1} { // the last column may repeat the first
				vals, err := zarr.FromSlice([]uint64{1, uint64(n)}, make([]float32, n))
				if err != nil {
					t.Fatal(err)
				}
				a := &Array{Values: vals, CRS: space.LonLatCRS(), Transform: geozarr.Affine{d, 0, west, 0, -d, 10}}
				b, err := a.Bounds(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if math.Abs(b.West+180) > 1e-9 || math.Abs(b.East-180) > 1e-9 {
					t.Errorf("%d columns from %g: %g to %g", n, west, b.West, b.East)
				}
			}
		}
	}
}
