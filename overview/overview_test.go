package overview

import (
	"encoding/binary"
	"math"
	"os"
	"testing"
)

func readFloat32(t *testing.T, name string) []float64 {
	t.Helper()
	raw, err := os.ReadFile("../consistency/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]float64, len(raw)/4)
	for i := range out {
		out[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:])))
	}
	return out
}

func readUint8(t *testing.T, name string) []float64 {
	t.Helper()
	raw, err := os.ReadFile("../consistency/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]float64, len(raw))
	for i, b := range raw {
		out[i] = float64(b)
	}
	return out
}

// gdaladdo's answers, recorded by consistency/record.py, with no missing cells,
// where the half-valid rule and GDAL's agree.
func TestAgainstGdaladdo(t *testing.T) {
	const size = 100
	src := readFloat32(t, "overview_float.bin")
	for _, f := range []int{2, 5} {
		want := readFloat32(t, map[int]string{2: "overview_float_average_2.bin", 5: "overview_float_average_5.bin"}[f])
		got := make([]float64, len(want))
		Mean(src, size, size, f, got)
		worst := 0.0
		for i := range got {
			worst = max(worst, math.Abs(float64(float32(got[i]))-want[i]))
		}
		t.Logf("average, factor %d: worst difference %g", f, worst)
		if worst > 1e-3 {
			t.Errorf("average, factor %d: worst difference %g", f, worst)
		}
	}
	cat := readUint8(t, "overview_cat.bin")
	for _, f := range []int{2, 5} {
		want := readUint8(t, map[int]string{2: "overview_cat_mode_2.bin", 5: "overview_cat_mode_5.bin"}[f])
		got := make([]float64, len(want))
		Mode(cat, size, size, f, got)
		differ := 0
		for i := range got {
			if got[i] != want[i] {
				differ++
			}
		}
		t.Logf("mode, factor %d: %d of %d cells differ", f, differ, len(got))
		if differ != 0 {
			t.Errorf("mode, factor %d: %d of %d cells differ", f, differ, len(got))
		}
	}
}

func TestHalfValidRule(t *testing.T) {
	n := math.NaN()
	src := []float64{1, 3, 5, n, 9, n, 2, 4, 7, n, n, n}
	dst := make([]float64, 3)
	Mean(src, 2, 6, 2, dst)
	if dst[0] != 2.5 || dst[1] != 6 || !math.IsNaN(dst[2]) {
		t.Errorf("mean %v", dst)
	}
	Sum(src, 2, 6, 2, dst)
	if dst[0] != 10 || dst[1] != 12 || dst[2] != 9 {
		t.Errorf("sum %v", dst)
	}
	// Blocks [1 1; n n] and [2 n; 4 5]: two of four valid is enough, and a tie
	// goes to the value that reached the top count first.
	Mode([]float64{1, 1, 2, n, n, n, 4, 5}, 2, 4, 2, dst[:2])
	if dst[0] != 1 || dst[1] != 2 {
		t.Errorf("mode %v", dst[:2])
	}
	// One of four valid isn't enough.
	Mode([]float64{1, n, n, n}, 2, 2, 2, dst[:1])
	if !math.IsNaN(dst[0]) {
		t.Errorf("mode of one in four: %v", dst[:1])
	}
}

func TestSumOfAllMissing(t *testing.T) {
	n := math.NaN()
	dst := make([]float64, 1)
	Sum([]float64{n, n, n, n}, 2, 2, 2, dst)
	if !math.IsNaN(dst[0]) {
		t.Errorf("sum %v", dst)
	}
}
