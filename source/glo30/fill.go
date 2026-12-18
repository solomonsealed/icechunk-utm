package glo30

import (
	"context"
	"errors"
	"fmt"

	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
)

var _ source.Source = (*Router)(nil)

// More longitude tiles can meet a polar window than a UTM window of the
// same dimensions. Limit the candidate set proactively during sampling to
// avoid repeatedly exhausting the sampler's decoded-block budget. One
// individual pole-adjacent cell can still need a wider angular sector.
const polarPieceTiles = 16

// Fill samples one 25 m chunk from the catalog's identity-pinned rasters.
// Unlisted areas stay invalid. Large polar windows and windows exceeding a
// tile or decoded-block cap are subdivided into smaller destination pieces.
// Every piece uses the same source halo and cell-centred sampling policy.
func (r *Router) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.Rows == 0 || w.Cols == 0 {
		return nil
	}
	if w.Rows > space.ChunkCells || w.Cols > space.ChunkCells || len(dst) < w.Len() || len(valid) < w.Len() {
		return fmt.Errorf("glo30: expected one chunk's worth of destination and validity cells")
	}
	clear(valid[:w.Len()])
	return r.fillPiece(ctx, w, w, dst, valid)
}

func (r *Router) fillPiece(ctx context.Context, whole, w space.Window, dst []float64, valid []bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ids, err := r.tileIDs(w)
	canSplit := w.Rows > 1 || w.Cols > 1
	if canSplit && (errors.Is(err, errTileLimit) || !w.Zone.IsUTM() && len(ids) > polarPieceTiles) {
		return r.fillHalves(ctx, whole, w, dst, valid)
	}
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	blockLimit := false
	err = r.WithWindow(ctx, w, func(tiles []TileRaster) error {
		inputs := make([]source.MosaicTile, len(tiles))
		for i, t := range tiles {
			inputs[i] = source.MosaicTile{Key: t.Key, Raster: t.Raster}
		}
		mosaic, err := source.NewRasterMosaic(inputs)
		if err != nil {
			return err
		}
		// The sampler expects a contiguous piece. Allocate its scratch
		// within the lease, and copy only a successful result into the
		// caller's strided output. A block-limit failure discards the
		// scratch before processing the smaller pieces.
		values, mask := make([]float64, w.Len()), make([]bool, w.Len())
		err = mosaic.Fill(ctx, w, values, mask)
		blockLimit = errors.Is(err, warp.ErrTooLarge)
		if err != nil {
			return err
		}
		for row := range w.Rows {
			i := (w.Row-whole.Row+row)*whole.Cols + w.Col - whole.Col
			j := row * w.Cols
			copy(dst[i:i+w.Cols], values[j:j+w.Cols])
			copy(valid[i:i+w.Cols], mask[j:j+w.Cols])
		}
		return nil
	})
	if blockLimit && canSplit {
		return r.fillHalves(ctx, whole, w, dst, valid)
	}
	return err
}

// Halve the longer dimension and process the halves serially, so every
// nested sampler has the router's normal resource limits and released leases.
func (r *Router) fillHalves(ctx context.Context, whole, w space.Window, dst []float64, valid []bool) error {
	a, b := w, w
	if w.Rows >= w.Cols && w.Rows > 1 {
		a.Rows = w.Rows / 2
		b.Row += a.Rows
		b.Rows -= a.Rows
	} else {
		a.Cols = w.Cols / 2
		b.Col += a.Cols
		b.Cols -= a.Cols
	}
	if err := r.fillPiece(ctx, whole, a, dst, valid); err != nil {
		return err
	}
	return r.fillPiece(ctx, whole, b, dst, valid)
}
