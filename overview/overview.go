// Package overview computes coarse cells from the blocks of fine cells under
// them. NaN stands for no data.
package overview

import "slices"

// Mean sets dst to the mean of each factor × factor block of src, valid when at
// least half the block is, as utm does. src is rows × cols, both multiples of
// factor, and dst (rows/factor) × (cols/factor).
func Mean(src []float64, rows, cols, factor int, dst []float64) {
	need := (factor*factor + 1) / 2
	each(src, rows, cols, factor, dst, func(block []float64) float64 {
		sum, n := 0.0, 0
		for _, v := range block {
			if v == v {
				sum += v
				n++
			}
		}
		if n < need {
			return nan
		}
		return sum / float64(n)
	})
}

// Mode sets dst to the commonest value of each block, valid when at least half
// the block is. On a tie the value that reached the top count first wins, as
// in GDAL.
func Mode(src []float64, rows, cols, factor int, dst []float64) {
	need := (factor*factor + 1) / 2
	values := make([]float64, 0, factor*factor)
	counts := make([]int, 0, factor*factor)
	each(src, rows, cols, factor, dst, func(block []float64) float64 {
		values, counts = values[:0], counts[:0]
		best, bestN, n := nan, 0, 0
		for _, v := range block {
			if v != v {
				continue
			}
			n++
			i := slices.Index(values, v)
			if i < 0 {
				i = len(values)
				values, counts = append(values, v), append(counts, 0)
			}
			counts[i]++
			if counts[i] > bestN {
				best, bestN = v, counts[i]
			}
		}
		if n < need {
			return nan
		}
		return best
	})
}

// Sum sets dst to the total of each block's valid cells, for extensive
// quantities. A block with no valid cell has no data.
func Sum(src []float64, rows, cols, factor int, dst []float64) {
	each(src, rows, cols, factor, dst, func(block []float64) float64 {
		sum, n := 0.0, 0
		for _, v := range block {
			if v == v {
				sum += v
				n++
			}
		}
		if n == 0 {
			return nan
		}
		return sum
	})
}

var nan = func() float64 { var z float64; return z / z }()

func each(src []float64, rows, cols, factor int, dst []float64, f func(block []float64) float64) {
	block := make([]float64, factor*factor)
	outCols := cols / factor
	for r := 0; r < rows/factor; r++ {
		for c := range outCols {
			k := 0
			for i := range factor {
				row := src[(r*factor+i)*cols+c*factor:]
				k += copy(block[k:], row[:factor])
			}
			dst[r*outCols+c] = f(block)
		}
	}
}
