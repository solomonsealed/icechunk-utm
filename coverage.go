package utmdb

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/solomonsealed/icechunk-utm/space"
)

// chunkSpan is a half-open interval of column chunk indices in one chunk row.
type chunkSpan struct{ first, end uint64 }

// coverageWindows plans the union of the candidate chunk positions of the
// footprints. It collects and merges column intervals per chunk row, keeping
// large connected regions as row runs rather than allocating one map entry
// per chunk. Window.Chunks later visits every candidate exactly once.
func coverageWindows(ctx context.Context, boxes []space.Box, level space.Level, size uint64) ([]space.Window, int, error) {
	if !slices.Contains(space.Levels(), level) || (size != space.ChunkCells && size != 500 && size != 250) {
		return nil, 0, fmt.Errorf("utmdb: invalid coverage layout %s, chunk %d", level, size)
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	byZone := map[space.Zone]map[uint64][]chunkSpan{}
	for i, box := range boxes {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if !validCoverageBox(box) {
			return nil, 0, fmt.Errorf("utmdb: invalid coverage box %d: %+v", i, box)
		}
		for _, w := range space.Cover(box, level) {
			rows := byZone[w.Zone]
			if rows == nil {
				rows = map[uint64][]chunkSpan{}
				byZone[w.Zone] = rows
			}
			span := chunkSpan{w.Col / size, (w.Col+w.Cols-1)/size + 1}
			start, end := w.Row/size, (w.Row+w.Rows-1)/size+1
			for r := start; r < end; r++ {
				rows[r] = append(rows[r], span)
			}
		}
	}
	var windows []space.Window
	var count uint64
	for _, zone := range space.Zones() {
		rows := byZone[zone]
		gridRows, gridCols := (space.Layout{Zone: zone, Level: level}).Shape()
		for _, r := range slices.Sorted(maps.Keys(rows)) {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			spans := rows[r]
			slices.SortFunc(spans, func(a, b chunkSpan) int { return cmp.Compare(a.first, b.first) })
			merged := spans[:0]
			for _, s := range spans {
				if n := len(merged); n > 0 && s.first <= merged[n-1].end {
					merged[n-1].end = max(merged[n-1].end, s.end)
				} else {
					merged = append(merged, s)
				}
			}
			for _, s := range merged {
				row, col := r*size, s.first*size
				w := space.Window{Zone: zone, Level: level, Row: row, Col: col,
					Rows: min(size, gridRows-row), Cols: min(s.end*size, gridCols) - col}
				windows = append(windows, w)
				count += s.end - s.first
				if count > math.MaxInt {
					return nil, 0, fmt.Errorf("%w: coverage has more than %d chunks", ErrTooLarge, math.MaxInt)
				}
			}
		}
	}
	return windows, int(count), nil
}

func validCoverageBox(b space.Box) bool {
	for _, v := range []float64{b.West, b.South, b.East, b.North} {
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return false
		}
	}
	return b.West >= -180 && b.West <= 180 && b.East >= -180 && b.East <= 180 &&
		b.South >= -90 && b.North <= 90 && b.South <= b.North
}
