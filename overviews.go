package utmdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/icezarr"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/raster-go/overview"
	zarr "github.com/solomonsealed/zarr-go"
)

const (
	overviewLayerKey = "utm:overviews_of"
	overviewBaseKey  = "utm:overviews_base"
	overviewZoneKey  = "utm:overviews_zone"
	overviewSinceKey = "utm:overviews_since"
)

// OverviewOptions tunes RebuildOverviews.
type OverviewOptions struct {
	// Since is the version whose overviews are current, so only what changed
	// after it is rebuilt. If nil, it is what the last rebuild of the layer
	// reflects, or nothing, which rebuilds from every native chunk. A rebuild
	// from nothing doesn't clear overview cells whose fine chunks were deleted.
	Since *icechunk.Version
	// Zone selects one zone for a checkpointed rebuild (zero rebuilds the
	// whole layer as usual). A zone rebuild requires an explicit Since,
	// NativeSnapshot and ExpectedSnapshot. It commits a checkpoint even if
	// there were no changed overview chunks.
	Zone space.Zone
	// NativeSnapshot pins the native data to which this zone's overviews
	// correspond. The selected zone's native chunk identities must still
	// agree with it at the branch tip.
	NativeSnapshot icechunk.SnapshotID
	// ExpectedSnapshot requires the exact branch tip. A changed tip fails
	// with ErrConflict without retrying or rebasing.
	ExpectedSnapshot icechunk.SnapshotID
	// Progress reports each successfully processed parent chunk, including
	// chunks that did not change. The callback runs before the zone commit.
	Progress func(zone space.Zone, level space.Level)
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
	if opts.Zone != 0 && (opts.Since == nil || opts.NativeSnapshot == (icechunk.SnapshotID{}) || opts.ExpectedSnapshot == (icechunk.SnapshotID{})) {
		return nil, fmt.Errorf("utmdb: a zone overview checkpoint needs explicit since, native and expected snapshots")
	}
	for attempt := 1; ; attempt++ {
		res, err := db.rebuild(ctx, layer, opts)
		if err == nil || opts.ExpectedSnapshot != (icechunk.SnapshotID{}) || !errors.Is(err, icechunk.ErrConflict) || attempt == maxAttempts {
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
	checkTip := opts.ExpectedSnapshot != (icechunk.SnapshotID{})
	if checkTip && base != opts.ExpectedSnapshot {
		return nil, &icechunk.ConflictError{Branch: db.Branch, Expected: opts.ExpectedSnapshot, Actual: base}
	}
	zones := l.zones
	var native *icechunk.Session
	if opts.Zone != 0 {
		if !l.hasZone(opts.Zone) {
			return nil, fmt.Errorf("%w: %s in %q", ErrZone, opts.Zone, layer)
		}
		zones = []space.Zone{opts.Zone}
		native, err = db.repo.ReadonlySession(ctx, icechunk.AtSnapshot(opts.NativeSnapshot))
		if err != nil {
			return nil, err
		}
	}
	from, err := db.overviewBase(ctx, layer, opts.Since)
	if err != nil {
		return nil, err
	}
	if native != nil {
		// The baseline must precede the pinned native snapshot on this
		// branch: a checkpoint for an unrelated branch cannot establish
		// that this zone's pyramid reflects its native data.
		nativeSeen, sinceSeen := false, false
		for si, err := range db.repo.Ancestry(ctx, icechunk.AtSnapshot(base)) {
			if err != nil {
				return nil, err
			}
			if si.ID == opts.NativeSnapshot {
				nativeSeen = true
			}
			if nativeSeen && si.ID == from.SnapshotID() {
				sinceSeen = true
				break
			}
		}
		if !sinceSeen {
			return nil, fmt.Errorf("utmdb: overview checkpoint's native snapshot and baseline must be on branch ancestry")
		}
	}
	var paths []string
	for _, z := range zones {
		for _, v := range l.Variables {
			paths = append(paths, arrayPath(z, layer, l.native, v.Name))
		}
	}
	logged, ok := db.loggedChunks(ctx, from, s, paths)
	res := &Result{Chunks: map[space.Zone]int{}}
	total := 0
	for _, z := range zones {
		for _, v := range l.Variables {
			path := arrayPath(z, layer, l.native, v.Name)
			if native != nil {
				a, err := native.Node(path)
				if err != nil {
					return nil, err
				}
				b, err := s.Node(path)
				if err != nil {
					return nil, err
				}
				if !bytes.Equal(a.ZarrMetadata, b.ZarrMetadata) {
					return nil, fmt.Errorf("utmdb: native array metadata in zone %s changed after the pinned snapshot: %w", z, icechunk.ErrConflict)
				}
				changed, err := changedChunks(ctx, native, s, path)
				if err != nil {
					return nil, err
				}
				if len(changed) != 0 {
					return nil, fmt.Errorf("utmdb: native data in zone %s changed after the pinned snapshot: %w", z, icechunk.ErrConflict)
				}
			}
			dirty := logged[path]
			if !ok {
				if dirty, err = changedChunks(ctx, from, s, path); err != nil {
					return nil, err
				}
			}
			fine := l.native
			for len(dirty) > 0 {
				parent, factor, ok := fine.Parent()
				if !ok {
					break
				}
				next, err := rebuildLevel(ctx, s, l, z, v, fine, parent, factor, dirty, opts.Progress)
				if err != nil {
					return nil, err
				}
				res.Chunks[z] += len(next)
				total += len(next)
				dirty, fine = next, parent
			}
		}
	}
	if total == 0 && opts.Zone == 0 {
		return res, nil
	}
	metadata := map[string]any{overviewLayerKey: layer, overviewBaseKey: base.String()}
	message := fmt.Sprintf("overviews of %s: %d chunks", layer, total)
	if opts.Zone != 0 {
		metadata[overviewBaseKey] = opts.NativeSnapshot.String()
		metadata[overviewZoneKey] = opts.Zone.String()
		metadata[overviewSinceKey] = from.SnapshotID().String()
		message = fmt.Sprintf("overviews of %s, zone %s: %d chunks", layer, opts.Zone, total)
	}
	id, err := s.Commit(ctx, message, &icechunk.CommitOptions{Rebase: !checkTip, Metadata: metadata, AllowEmpty: opts.Zone != 0})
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
		if si.Metadata[overviewLayerKey] != layer || si.Metadata[overviewZoneKey] != nil {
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

// loggedChunks returns the chunks of some arrays that the commits after from
// wrote or deleted, by array path, as those commits' transaction logs list them.
// Where little changed in a large array, that is far less to read than what
// changedChunks compares. It reports false if the logs can't tell, because from
// isn't an ancestor of to or a log is missing, or if they may be more to read.
//
// A log also lists a chunk that a commit wrote as it was. The block above it
// then comes out as it was too.
func (db *DB) loggedChunks(ctx context.Context, from, to *icechunk.Session, paths []string) (map[string][][]uint32, bool) {
	if from == nil {
		return nil, false
	}
	compared := 0 // the manifests changedChunks would read
	for _, path := range paths {
		a, errA := from.Node(path)
		b, errB := to.Node(path)
		if errA != nil || errB != nil || a.ID != b.ID || a.Array == nil || b.Array == nil {
			return nil, false
		}
		if !sameManifests(a, b) {
			compared += len(a.Array.Manifests) + len(b.Array.Manifests)
		}
	}
	if compared == 0 {
		return nil, true
	}
	found := false
	var commits []icechunk.SnapshotInfo // those after from, newest first
	for si, err := range db.repo.Ancestry(ctx, icechunk.AtSnapshot(to.SnapshotID())) {
		if err != nil {
			return nil, false
		}
		if found = si.ID == from.SnapshotID(); found {
			break
		}
		commits = append(commits, si)
	}
	if !found {
		return nil, false
	}
	// No expired commit is missing here: expiry ties the oldest snapshot it keeps
	// to the repository's first one, which has no layer.
	//
	// A rebuild writes no native chunk, but its log is long if it was the first.
	// So begin after the rebuilds that directly follow from.
	start := from.SnapshotID()
	for n := len(commits) - 1; n >= 0 && commits[n].Metadata[overviewLayerKey] != nil; n-- {
		start, commits = commits[n].ID, commits[:n]
	}
	// The logs cover the whole grid, so what other layers wrote counts too.
	written, err := db.manifestsChanged(ctx, start, to)
	if err != nil || written > compared || len(commits) > compared {
		return nil, false
	}
	d, err := db.repo.Diff(ctx, icechunk.AtSnapshot(start), icechunk.AtSnapshot(to.SnapshotID()))
	if err != nil {
		return nil, false
	}
	chunks := map[string][][]uint32{}
	for _, path := range paths {
		chunks[path] = d.UpdatedChunks[path]
	}
	return chunks, true
}

// manifestsChanged counts the manifests that only one of two snapshots has.
func (db *DB) manifestsChanged(ctx context.Context, from icechunk.SnapshotID, to *icechunk.Session) (int, error) {
	s, err := db.repo.Snapshot(ctx, from)
	if err != nil {
		return 0, err
	}
	old, err := s.ManifestFiles()
	if err != nil {
		return 0, err
	}
	files, err := to.Snapshot().ManifestFiles()
	if err != nil {
		return 0, err
	}
	n, had := len(old), map[icechunk.ManifestID]bool{}
	for _, m := range old {
		had[m.ID] = true
	}
	for _, m := range files {
		if had[m.ID] {
			n--
		} else {
			n++
		}
	}
	return n, nil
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
func rebuildLevel(ctx context.Context, s *icechunk.Session, l *layerInfo, z space.Zone, v varInfo, fine, coarse space.Level, factor int, dirty [][]uint32, progress func(space.Zone, space.Level)) ([][]uint32, error) {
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
				fc.decode(src, fnd.Data[t*n*fc.size:])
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
		if progress != nil {
			progress(z, coarse)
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
