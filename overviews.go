package utmdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/icezarr"
	"github.com/solomonsealed/icechunk-utm/overview"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

const (
	overviewLayerKey = "utm:overviews_of"
	overviewBaseKey  = "utm:overviews_base"
)

// OverviewOptions tunes RebuildOverviews.
type OverviewOptions struct {
	// Since is the version whose overviews are current, so only what changed
	// after it is rebuilt. If nil, it is what the last rebuild of the layer
	// reflects, or nothing, which rebuilds from every native chunk. A rebuild
	// from nothing doesn't clear overview cells whose fine chunks were deleted.
	Since *icechunk.Version
}

// RebuildOverviews catches a layer's overviews up with its native level, in a
// commit of its own, whose metadata names the snapshot it reflects. It holds one
// fine and one coarse chunk at a time, rebuilds only the blocks under changed
// chunks, and stops going up when a block didn't change. Reads of coarse levels
// lag until it runs, so cut tags after it.
func (db *DB) RebuildOverviews(ctx context.Context, layer string, opts *OverviewOptions) (*Result, error) {
	if opts == nil {
		opts = &OverviewOptions{}
	}
	for attempt := 1; ; attempt++ {
		res, err := db.rebuild(ctx, layer, opts)
		if err == nil || !errors.Is(err, icechunk.ErrConflict) || attempt == maxAttempts {
			return res, err
		}
		if err := backoff(ctx, attempt); err != nil {
			return nil, err
		}
	}
}

func (db *DB) rebuild(ctx context.Context, layer string, opts *OverviewOptions) (*Result, error) {
	s, err := db.repo.WritableSession(ctx, db.Branch)
	if err != nil {
		return nil, err
	}
	l, err := loadLayer(s, layer)
	if err != nil {
		return nil, err
	}
	base := s.SnapshotID()
	from, err := db.overviewBase(ctx, layer, opts.Since)
	if err != nil {
		return nil, err
	}
	res := &Result{Chunks: map[space.Zone]int{}}
	total := 0
	for _, z := range l.zones {
		for _, v := range l.Variables {
			dirty, err := changedChunks(ctx, from, s, arrayPath(z, layer, l.native, v.Name))
			if err != nil {
				return nil, err
			}
			fine := l.native
			for len(dirty) > 0 {
				parent, factor, ok := fine.Parent()
				if !ok {
					break
				}
				next, err := rebuildLevel(ctx, s, l, z, v, fine, parent, factor, dirty)
				if err != nil {
					return nil, err
				}
				res.Chunks[z] += len(next)
				total += len(next)
				dirty, fine = next, parent
			}
		}
	}
	if total == 0 {
		return res, nil
	}
	id, err := s.Commit(ctx, fmt.Sprintf("overviews of %s: %d chunks", layer, total), &icechunk.CommitOptions{
		Rebase:   true,
		Metadata: map[string]any{overviewLayerKey: layer, overviewBaseKey: base.String()},
	})
	if err != nil {
		return nil, err
	}
	res.Snapshot = id
	return res, nil
}

// overviewBase returns the session to diff against, nil to rebuild from nothing.
func (db *DB) overviewBase(ctx context.Context, layer string, since *icechunk.Version) (*icechunk.Session, error) {
	if since != nil {
		return db.repo.ReadonlySession(ctx, *since)
	}
	for si, err := range db.repo.Ancestry(ctx, icechunk.AtBranch(db.Branch)) {
		if err != nil {
			return nil, err
		}
		if si.Metadata[overviewLayerKey] != layer {
			continue
		}
		text, _ := si.Metadata[overviewBaseKey].(string)
		id, err := icechunk.ParseSnapshotID(text)
		if err != nil {
			return nil, nil
		}
		s, err := db.repo.ReadonlySession(ctx, icechunk.AtSnapshot(id))
		if errors.Is(err, icechunk.ErrSnapshotNotFound) {
			return nil, nil // expired: rebuild from nothing
		}
		return s, err
	}
	return nil, nil
}

// chunkIdent is what identifies a chunk's bytes.
type chunkIdent struct {
	kind           icechunk.ChunkRefKind
	id             icechunk.ChunkID
	location       string
	offset, length uint64
	inline         string
}

func identOf(r *icechunk.ChunkRef) chunkIdent {
	return chunkIdent{r.Kind, r.ID, r.Location, r.Offset, r.Length, string(r.Inline)}
}

func coordsKey(c []uint32) string { return fmt.Sprint(c) }

// changedChunks returns the chunks of an array that differ between two
// sessions, by comparing chunk references. Arrays no commit touched share their
// manifests, and cost nothing. A nil from means every chunk.
func changedChunks(ctx context.Context, from, to *icechunk.Session, path string) ([][]uint32, error) {
	type entry struct {
		coords []uint32
		ident  chunkIdent
	}
	old := map[string]entry{}
	if from != nil {
		fn, err := from.Node(path)
		switch {
		case err == nil:
			tn, err := to.Node(path)
			if err != nil {
				return nil, err
			}
			if sameManifests(fn, tn) {
				return nil, nil
			}
			for e, err := range from.ChunkRefs(ctx, path) {
				if err != nil {
					return nil, err
				}
				old[coordsKey(e.Coords)] = entry{slices.Clone(e.Coords), identOf(e.Ref)}
			}
		case !errors.Is(err, icechunk.ErrNodeNotFound):
			return nil, err
		}
	}
	var out [][]uint32
	for e, err := range to.ChunkRefs(ctx, path) {
		if err != nil {
			return nil, err
		}
		k := coordsKey(e.Coords)
		if prev, ok := old[k]; !ok || prev.ident != identOf(e.Ref) {
			out = append(out, slices.Clone(e.Coords))
		}
		delete(old, k)
	}
	for _, e := range old { // what's left was deleted
		out = append(out, e.coords)
	}
	return out, nil
}

func sameManifests(a, b *icechunk.Node) bool {
	if a.Array == nil || b.Array == nil || len(a.Array.Manifests) != len(b.Array.Manifests) {
		return false
	}
	for i := range a.Array.Manifests {
		if a.Array.Manifests[i].ID != b.Array.Manifests[i].ID {
			return false
		}
	}
	return true
}

// rebuildLevel recomputes the blocks of a coarse level under changed fine
// chunks, and returns the coarse chunks that changed.
func rebuildLevel(ctx context.Context, s *icechunk.Session, l *layerInfo, z space.Zone, v varInfo, fine, coarse space.Level, factor int, dirty [][]uint32) ([][]uint32, error) {
	fa, err := icezarr.OpenArray(ctx, s, arrayPath(z, l.Name, fine, v.Name), nil)
	if err != nil {
		return nil, err
	}
	fc, err := newCodec(fa)
	if err != nil {
		return nil, err
	}
	ca, err := icezarr.OpenArray(ctx, s, arrayPath(z, l.Name, coarse, v.Name), nil)
	if err != nil {
		return nil, err
	}
	cc, err := newCodec(ca)
	if err != nil {
		return nil, err
	}
	lead := len(l.Dims)
	f := uint32(factor)
	groups := map[string][][]uint32{}
	parents := map[string][]uint32{}
	for _, d := range dirty {
		p := slices.Clone(d)
		p[lead], p[lead+1] = d[lead]/f, d[lead+1]/f
		k := coordsKey(p)
		parents[k] = p
		groups[k] = append(groups[k], d)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var (
		out       [][]uint32
		src       []float64
		block     []float64
		tmp       [8]byte
		aggregate = overview.Mean
	)
	switch v.Aggregate {
	case Mode:
		aggregate = overview.Mode
	case Sum:
		aggregate = overview.Sum
	}
	for _, k := range keys {
		p := parents[k]
		cStart, cCount := chunkRegion(ca, p)
		nd, err := ca.Read(ctx, cStart, cCount)
		if err != nil {
			return nil, err
		}
		layers := 1 // cells along the dimensions before (y, x)
		for i := range lead {
			layers *= int(cCount[i])
		}
		cRows, cCols := int(cCount[lead]), int(cCount[lead+1])
		changed := false
		for _, d := range groups[k] {
			fStart, fCount := chunkRegion(fa, d)
			fnd, err := fa.Read(ctx, fStart, fCount)
			if err != nil {
				return nil, err
			}
			fRows, fCols := int(fCount[lead]), int(fCount[lead+1])
			if fRows%factor != 0 || fCols%factor != 0 {
				return nil, fmt.Errorf("utmdb: chunk %v of %s isn't a multiple of %d", d, fine, factor)
			}
			n := fRows * fCols
			if cap(src) < n {
				src = make([]float64, n)
			}
			src = src[:n]
			bRows, bCols := fRows/factor, fCols/factor
			if cap(block) < bRows*bCols {
				block = make([]float64, bRows*bCols)
			}
			block = block[:bRows*bCols]
			// The block's first cell in the coarse chunk's own coordinates.
			rowOff := int(fStart[lead]/uint64(factor) - cStart[lead])
			colOff := int(fStart[lead+1]/uint64(factor) - cStart[lead+1])
			for t := range layers {
				for i := range n {
					src[i] = fc.decode(fnd.Data, t*n+i)
				}
				aggregate(src, fRows, fCols, factor, block)
				for r := range bRows {
					for c := range bCols {
						j := t*cRows*cCols + (r+rowOff)*cCols + c + colOff
						if err := cc.encode(tmp[:], 0, block[r*bCols+c]); err != nil {
							return nil, fmt.Errorf("%s level %s zone %s: %w", l.Name, coarse, z, err)
						}
						e := nd.Data[j*cc.size : (j+1)*cc.size]
						if !bytes.Equal(e, tmp[:cc.size]) {
							copy(e, tmp[:cc.size])
							changed = true
						}
					}
				}
			}
		}
		if changed {
			if err := ca.Write(ctx, cStart, nd); err != nil {
				return nil, err
			}
			out = append(out, p)
		}
	}
	return out, nil
}

// chunkRegion returns the in-bounds region of a chunk of an array.
func chunkRegion(a *zarr.Array, coords []uint32) (start, count []uint64) {
	shape, chunks := a.Shape(), a.Chunks()
	start, count = make([]uint64, len(coords)), make([]uint64, len(coords))
	for i, c := range coords {
		start[i] = uint64(c) * chunks[i]
		count[i] = min(chunks[i], shape[i]-start[i])
	}
	return start, count
}
