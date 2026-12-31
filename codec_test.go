package utmdb

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"
)

// Every type decodes to the numbers it holds, scaled, and to NaN where a cell has the
// bytes of the fill value: 0 is not -0, and one NaN not another.
func TestDecode(t *testing.T) {
	rng := rand.New(rand.NewPCG(127, 0))
	for _, s := range []struct{ scale, offset float64 }{{1, 0}, {0.01, 0}, {1, -300}, {0.1, 273.15}} {
		testDecode(t, "int8", s.scale, s.offset, int8(-128), -128, -127, -1, 0, 127, int8(rng.Uint32()))
		testDecode(t, "int16", s.scale, s.offset, int16(-9999), -32768, -9999, -1, 0, 32767, int16(rng.Uint32()))
		testDecode(t, "int32", s.scale, s.offset, int32(math.MinInt32), math.MinInt32, -1, 0, math.MaxInt32, int32(rng.Uint32()))
		testDecode(t, "int64", s.scale, s.offset, int64(-1), math.MinInt64, -1, 0, 1<<53+1, math.MaxInt64, int64(rng.Uint64()))
		testDecode(t, "uint8", s.scale, s.offset, uint8(255), 0, 128, 254, 255, uint8(rng.Uint32()))
		testDecode(t, "uint16", s.scale, s.offset, uint16(0), 0, 1, 32768, 65535, uint16(rng.Uint32()))
		testDecode(t, "uint32", s.scale, s.offset, uint32(7), 0, 7, 1<<31, math.MaxUint32, rng.Uint32())
		testDecode(t, "uint64", s.scale, s.offset, uint64(0), 0, 1, 1<<53+1, 1<<63, math.MaxUint64, rng.Uint64())
		zero32, zero64 := float32(math.Copysign(0, -1)), math.Copysign(0, -1)
		nan32, nan64 := float32(math.NaN()), math.NaN()
		inf32, inf64 := float32(math.Inf(1)), math.Inf(1)
		testDecode(t, "float32", s.scale, s.offset, float32(0), 0, zero32, nan32, inf32, -inf32, math.MaxFloat32, rng.Float32())
		testDecode(t, "float32", s.scale, s.offset, float32(-9999), 0, -9999, nan32, math.Float32frombits(0x7fc00001), rng.Float32())
		testDecode(t, "float64", s.scale, s.offset, nan64, 0, zero64, nan64, math.Float64frombits(0x7ff8000000000002), inf64, 1e300, rng.Float64())
	}
}

func testDecode[T int8 | int16 | int32 | int64 | uint8 | uint16 | uint32 | uint64 | float32 | float64](t *testing.T, name string, scale, offset float64, fill T, cells ...T) {
	t.Helper()
	dt := zarr.MustDataType(name)
	stored := func(v ...T) []byte {
		var b bytes.Buffer
		binary.Write(&b, binary.LittleEndian, v)
		return b.Bytes()
	}
	c := &codec{kind: dt.Kind, size: dt.Size, scale: scale, offset: offset, fill: stored(fill)}
	got := make([]float64, len(cells))
	c.decode(got, append(stored(cells...), 1, 2, 3)) // more bytes than it needs
	for i, v := range cells {
		want := float64(v)
		if bytes.Equal(stored(v), c.fill) {
			want = math.NaN()
		} else if scale != 1 || offset != 0 {
			want = want*scale + offset
		}
		if math.IsNaN(want) != math.IsNaN(got[i]) || !math.IsNaN(want) && math.Float64bits(got[i]) != math.Float64bits(want) {
			t.Errorf("%s %v with the fill value %v, scale %v and offset %v: %v, want %v", name, v, fill, scale, offset, got[i], want)
		}
	}
}
