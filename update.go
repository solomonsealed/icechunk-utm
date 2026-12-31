package utmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/icezarr"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

// Source is where Update gets values. It is an alias, of the same interface
// type as source.Source, so that a Shifter in another package can return
// one without importing this package.
type Source = interface {
	// Bounds is a box in WGS 84 holding everything the source can answer.
	// Sources whose footprint depends on the cell size can additionally
	// implement BoundsAt(context.Context, space.Level) (space.Box, error).
	// A sparse source can instead implement
	// CoverageAt(context.Context, space.Level) ([]space.Box, error), returning
	// conservative WGS 84 footprints whose union holds every cell it answers
	// at that level. The planner visits each intersecting chunk once, including
	// the rest of that chunk, so Fill must leave cells without source data
	// invalid, including gaps between footprints. An empty union has no work.
	Bounds(ctx context.Context) (space.Box, error)
	// Frame names the source's horizontal frame and, for heights, its vertical
	// datum.
	Frame() space.Frame
	// Fill answers for the cell centres of one window of one zone, at most a
	// chunk. It sets dst, in physical units, and valid, for row-major cells it
	// has an answer for. A cell left invalid keeps its stored value, and a NaN
	// answer erases it. A source samples from its own data, once per zone. Fill
	// must be safe for concurrent use if UpdateOptions.Concurrency is above 1.
	Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error
}

// A Shifter is a Source that can shift itself into its layer's frame. Update
// shifts a source in another frame if it is one, and refuses it with
// ErrFrame if it isn't, or can't be shifted.
type Shifter interface {
	Source
	// Shift returns the source with positions in the grid's frame,
	// space.Datum at space.Epoch, and heights in vertical, or as they are if
	// vertical is empty.
	Shift(vertical string) (Source, error)
}

// A Patch is one source applied to one variable of a layer.
type Patch struct {
	Layer string
	// Variable defaults to the layer's own.
	Variable string
	// At is the index along the layer's dimensions before (y, x).
	At     []uint64
	Source Source
	// Merge combines a cell's stored value (NaN for none) with the source's.
	// The source's value replaces it if nil.
	Merge func(old, new float64) float64
	// AssumeFrame accepts a source in another frame as it is, for a stated
	// reason, which goes in the commit's metadata.
	AssumeFrame string
}

// UpdateOptions tunes Update.
type UpdateOptions struct {
	// Job identifies the update. Queues deliver at least once, so an update
	// whose job already committed returns that commit and writes nothing,
	// including when that commit lands while this update runs.
	Job string
	// Message is the commit message.
	Message string
	// Metadata goes in the commit. It is kept small, on purpose: it stays in the
	// repo object, which every commit rewrites.
	Metadata map[string]any
	// Concurrency is the chunks worked on at once. 1 if zero, as in a Worker.
	Concurrency int
	// ExpectedSnapshot requires the branch tip used to prepare the patches.
	// With a nonzero ID, a changed tip returns icechunk.ErrConflict and
	// Update does not retry or rebase. An already committed Job is still
	// returned normally.
	ExpectedSnapshot icechunk.SnapshotID
	// MaxChunks, if set, is the most chunks the update may cover: counted from
	// the bounds or coverage of its sources, which bounds the chunks it writes.
	// A larger update fails with ErrTooLarge before anything is read or written, as a
	// queue's job must fit in one Worker invocation.
	MaxChunks int
}

// A Result says what an update did.
type Result struct {
	// Snapshot is the commit, zero if nothing changed.
	Snapshot icechunk.SnapshotID
	// Chunks counts the chunks written per zone.
	Chunks map[space.Zone]int
	// AlreadyApplied reports that the job had committed before.
	AlreadyApplied bool
}

const (
	jobKey      = "utm:job"
	assumedKey  = "utm:assumed_frame"
	frameKey    = "utm:frame"
	maxMetadata = 4096
	maxAttempts = 32
	jobLookback = 1000
)

// Update applies patches in one atomic commit: a patch across a zone boundary
// appears in both zones or in neither. A conflict means another commit wrote
// the same chunk, so the update re-runs from the new tip. ExpectedSnapshot
// requires the original tip instead. RebuildOverviews updates overviews in
// a separate commit.
func (db *DB) Update(ctx context.Context, opts *UpdateOptions, patches ...Patch) (*Result, error) {
	if opts == nil {
		opts = &UpdateOptions{}
	}
	md := map[string]any{}
	for k, v := range opts.Metadata {
		md[k] = v
	}
	if opts.Job != "" {
		md[jobKey] = opts.Job
	}
	var assumed []string
	var frames []map[string]any
	for _, p := range patches {
		if p.AssumeFrame != "" {
			assumed = append(assumed, p.AssumeFrame)
		}
		if f := frameRecord(p.Source.Frame()); f != nil {
			frames = append(frames, f)
		}
	}
	if assumed != nil {
		md[assumedKey] = assumed
	}
	if frames != nil {
		md[frameKey] = frames
	}
	raw, err := json.Marshal(md)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxMetadata {
		return nil, fmt.Errorf("%w: %d bytes, over %d", ErrMetadata, len(raw), maxMetadata)
	}
	if opts.ExpectedSnapshot != (icechunk.SnapshotID{}) {
		return db.apply(ctx, opts, md, patches)
	}
	for attempt := 1; ; attempt++ {
		res, err := db.apply(ctx, opts, md, patches)
		if err == nil || !errors.Is(err, icechunk.ErrConflict) || attempt == maxAttempts {
			return res, err
		}
		if err := backoff(ctx, attempt); err != nil {
			return nil, err
		}
	}
}

// backoff waits before re-running after a conflict: randomly, up to 2^attempt
// × 10 ms and at most 2 s, so writers on one chunk land one after another.
func backoff(ctx context.Context, attempt int) error {
	limit := min(10*time.Millisecond<<min(attempt, 8), 2*time.Second)
	select {
	case <-time.After(rand.N(limit)):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// findJob looks for a commit of job in the ancestry of snapshot from.
func (db *DB) findJob(ctx context.Context, job string, from icechunk.SnapshotID) (icechunk.SnapshotID, bool, error) {
	n := 0
	for si, err := range db.repo.Ancestry(ctx, icechunk.AtSnapshot(from)) {
		if err != nil {
			return icechunk.SnapshotID{}, false, err
		}
		if si.Metadata[jobKey] == job {
			return si.ID, true, nil
		}
		if n++; n == jobLookback {
			break
		}
	}
	return icechunk.SnapshotID{}, false, nil
}

func (db *DB) apply(ctx context.Context, opts *UpdateOptions, md map[string]any, patches []Patch) (*Result, error) {
	s, err := db.repo.WritableSession(ctx, db.Branch)
	if err != nil {
		return nil, err
	}
	// Look for the job from the snapshot this session starts at, on every
	// attempt, not from a separate read of the branch. A delivery of the same
	// job that commits after that wrote the chunks this one writes, so Commit
	// refuses to rebase over it, and the next attempt finds it here.
	if opts.Job != "" {
		id, found, err := db.findJob(ctx, opts.Job, s.SnapshotID())
		if err != nil {
			return nil, err
		}
		if found {
			return &Result{Snapshot: id, Chunks: map[space.Zone]int{}, AlreadyApplied: true}, nil
		}
	}
	checkTip := opts.ExpectedSnapshot != (icechunk.SnapshotID{})
	if checkTip && s.SnapshotID() != opts.ExpectedSnapshot {
		return nil, &icechunk.ConflictError{Branch: db.Branch, Expected: opts.ExpectedSnapshot, Actual: s.SnapshotID()}
	}
	res := &Result{Chunks: map[space.Zone]int{}}
	layers := map[string]*layerInfo{}
	runs := make([]*patchRun, len(patches))
	covered := 0
	for i, p := range patches {
		l := layers[p.Layer]
		if l == nil {
			if l, err = loadLayer(s, p.Layer); err != nil {
				return nil, err
			}
			layers[p.Layer] = l
		}
		if runs[i], err = newPatchRun(s, l, p, res); err != nil {
			return nil, err
		}
		n, err := runs[i].plan(ctx)
		if err != nil {
			return nil, err
		}
		covered += n
	}
	if opts.MaxChunks > 0 && covered > opts.MaxChunks {
		return nil, fmt.Errorf("%w: the update covers %d chunks, over %d", ErrTooLarge, covered, opts.MaxChunks)
	}
	for _, u := range runs {
		if err := u.run(ctx, opts.Concurrency); err != nil {
			return nil, err
		}
	}
	total := 0
	for _, n := range res.Chunks {
		total += n
	}
	if total == 0 {
		return res, nil
	}
	msg := opts.Message
	if msg == "" {
		var names []string
		for name := range layers {
			names = append(names, name)
		}
		slices.Sort(names)
		msg = fmt.Sprintf("update %s: %d chunks", strings.Join(names, ", "), total)
	}
	id, err := s.Commit(ctx, msg, &icechunk.CommitOptions{Rebase: !checkTip, Metadata: md})
	if errors.Is(err, icechunk.ErrNoChanges) { // only erased what wasn't there
		return &Result{Chunks: map[space.Zone]int{}}, nil
	}
	if err != nil {
		return nil, err
	}
	res.Snapshot = id
	return res, nil
}

// patchRun writes one patch's chunks.
type patchRun struct {
	s        *icechunk.Session
	layer    *layerInfo
	variable string
	patch    Patch
	src      Source // the patch's source, shifted into the layer's frame
	res      *Result
	chunk    uint64
	windows  []space.Window // the source covers, from plan
	onWindow func()         // successful candidate, for ingest progress only

	mu     sync.Mutex
	arrays map[space.Zone]*openArray
}

type openArray struct {
	a *zarr.Array
	c *codec
}

func newPatchRun(s *icechunk.Session, l *layerInfo, p Patch, res *Result) (*patchRun, error) {
	v, err := l.variable(p.Variable)
	if err != nil {
		return nil, err
	}
	if err := l.checkAt(p.At); err != nil {
		return nil, err
	}
	src := p.Source
	if p.AssumeFrame == "" {
		if err := l.inFrame(src.Frame()); err != nil {
			sh, ok := src.(Shifter)
			if !ok {
				return nil, err
			}
			if src, err = sh.Shift(l.Vertical); err != nil {
				return nil, fmt.Errorf("%w: %w", ErrFrame, err)
			}
			if err := l.inFrame(src.Frame()); err != nil {
				return nil, err
			}
		}
	}
	return &patchRun{s: s, layer: l, variable: v.Name, patch: p, src: src, res: res, chunk: l.SpatialChunk, arrays: map[space.Zone]*openArray{}}, nil
}

// inFrame returns an error wrapping ErrFrame unless a source's frame is the
// layer's.
func (l *layerInfo) inFrame(f space.Frame) error {
	if f.Horizontal != space.WGS84 {
		return fmt.Errorf("%w: %q, want %s (or Patch.AssumeFrame, with the reason)", ErrFrame, f.Horizontal, space.WGS84)
	}
	if l.Vertical != "" && f.Vertical != l.Vertical {
		return fmt.Errorf("%w: vertical datum %q, want %q", ErrFrame, f.Vertical, l.Vertical)
	}
	return nil
}

// frameRecord returns what a commit's metadata records of a source's frame:
// its datum, epoch and vertical datum. It is nil for a source that names
// neither a datum nor an epoch, such as one in plain WGS 84.
func frameRecord(f space.Frame) map[string]any {
	if f.Datum == "" && f.Epoch == 0 {
		return nil
	}
	r := map[string]any{}
	if f.Datum != "" {
		r["datum"] = f.Datum
	}
	if f.Epoch != 0 {
		r["epoch"] = f.Epoch
	}
	if f.Vertical != "" {
		r["vertical"] = f.Vertical
	}
	return r
}

func (u *patchRun) array(ctx context.Context, z space.Zone) (*openArray, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if a := u.arrays[z]; a != nil {
		return a, nil
	}
	if !u.layer.hasZone(z) {
		return nil, fmt.Errorf("%w: %s in %q", ErrZone, z, u.layer.Name)
	}
	a, err := icezarr.OpenArray(ctx, u.s, arrayPath(z, u.layer.Name, u.layer.native, u.variable), nil)
	if err != nil {
		return nil, err
	}
	c, err := newCodec(a)
	if err != nil {
		return nil, err
	}
	u.arrays[z] = &openArray{a, c}
	return u.arrays[z], nil
}

// plan finds the windows the patch's source covers, and returns how many
// chunks they span.
func (u *patchRun) plan(ctx context.Context) (int, error) {
	windows, n, err := SourceWindows(ctx, u.src, u.layer.native, u.chunk)
	u.windows = windows
	return n, err
}

// SourceWindows returns the candidate windows and number of native chunks
// that Update or Ingest would plan for a source already in the layer's frame.
// It uses sparse coverage if the source provides it. Callers can use this
// before creating a repository to lock the geographic work and bound its size.
// A window may contain cells for which the source has no valid value.
func SourceWindows(ctx context.Context, src Source, level space.Level, chunk uint64) ([]space.Window, int, error) {
	if src == nil {
		return nil, 0, fmt.Errorf("utmdb: source required for coverage planning")
	}
	if !slices.Contains(space.Levels(), level) || (chunk != space.ChunkCells && chunk != 500 && chunk != 250) {
		return nil, 0, fmt.Errorf("utmdb: invalid coverage layout %s, chunk %d", level, chunk)
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if sparse, ok := src.(interface {
		CoverageAt(context.Context, space.Level) ([]space.Box, error)
	}); ok {
		boxes, err := sparse.CoverageAt(ctx, level)
		if err != nil {
			return nil, 0, err
		}
		return coverageWindows(ctx, boxes, level, chunk)
	}
	var box space.Box
	var err error
	if sized, ok := src.(interface {
		BoundsAt(context.Context, space.Level) (space.Box, error)
	}); ok {
		box, err = sized.BoundsAt(ctx, level)
	} else {
		box, err = src.Bounds(ctx)
	}
	if err != nil {
		return nil, 0, err
	}
	windows := space.Cover(box, level)
	n := 0
	for _, w := range windows {
		n += chunksAcross(w.Row, w.Rows, chunk) * chunksAcross(w.Col, w.Cols, chunk)
	}
	return windows, n, nil
}

// chunksAcross returns how many chunks of size cells cells [from, from+n) span.
func chunksAcross(from, n, size uint64) int {
	if n == 0 {
		return 0
	}
	return int((from+n-1)/size - from/size + 1)
}

func (u *patchRun) run(ctx context.Context, concurrency int) error {
	windows := u.windows
	if concurrency <= 1 {
		var b buffers
		for _, zw := range windows {
			for w := range zw.Chunks(u.chunk) {
				if err := u.window(ctx, w, &b); err != nil {
					return err
				}
				if u.onWindow != nil {
					u.onWindow()
				}
			}
		}
		return nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	tasks := make(chan space.Window)
	var wg sync.WaitGroup
	for range concurrency {
		wg.Go(func() {
			var b buffers
			for w := range tasks {
				if ctx.Err() != nil {
					continue
				}
				if err := u.window(ctx, w, &b); err != nil {
					cancel(err)
				} else if u.onWindow != nil {
					u.onWindow()
				}
			}
		})
	}
send:
	for _, zw := range windows {
		for w := range zw.Chunks(u.chunk) {
			select {
			case tasks <- w:
			case <-ctx.Done():
				break send
			}
		}
	}
	close(tasks)
	wg.Wait()
	return context.Cause(ctx)
}

// buffers are reused between windows: repeated large allocations are most of a
// Worker's peak memory.
type buffers struct {
	dst   []float64
	valid []bool
}

func (b *buffers) reset(n int) {
	if cap(b.dst) < n {
		b.dst, b.valid = make([]float64, n), make([]bool, n)
	}
	b.dst, b.valid = b.dst[:n], b.valid[:n]
	clear(b.valid)
}

// window writes one window, at most a chunk.
func (u *patchRun) window(ctx context.Context, w space.Window, b *buffers) error {
	all, none := w.Held()
	if none {
		return nil
	}
	b.reset(w.Len())
	if err := u.src.Fill(ctx, w, b.dst, b.valid); err != nil {
		return err
	}
	if !all {
		w.ClearUnheld(b.valid)
	}
	count := 0
	for _, v := range b.valid {
		if v {
			count++
		}
	}
	if count == 0 {
		return nil
	}
	oa, err := u.array(ctx, w.Zone)
	if err != nil {
		return err
	}
	chunk := w.Chunk(u.chunk)
	lead := len(u.patch.At)
	start := append(slices.Clone(u.patch.At), chunk.Row, chunk.Col)
	shape := make([]uint64, lead+2)
	for i := range lead {
		shape[i] = 1
	}
	shape[lead], shape[lead+1] = chunk.Rows, chunk.Cols

	// A chunk the window replaces whole needs no read.
	var nd *zarr.NDArray
	if chunk == w && count == w.Len() && u.patch.Merge == nil {
		dt := oa.a.DataType()
		nd = &zarr.NDArray{Shape: shape, DataType: dt, Data: make([]byte, w.Len()*dt.Size)}
	} else if nd, err = oa.a.Read(ctx, start, shape); err != nil {
		return err
	}
	rowOff, colOff := int(w.Row-chunk.Row), int(w.Col-chunk.Col)
	for r := range int(w.Rows) {
		for c := range int(w.Cols) {
			i := r*int(w.Cols) + c
			if !b.valid[i] {
				continue
			}
			j := (r+rowOff)*int(chunk.Cols) + c + colOff
			v := b.dst[i]
			if u.patch.Merge != nil {
				var old [1]float64
				oa.c.decode(old[:], nd.Data[j*oa.c.size:])
				v = u.patch.Merge(old[0], v)
			}
			if err := oa.c.encode(nd.Data, j, v); err != nil {
				return fmt.Errorf("%s zone %s: %w", u.layer.Name, w.Zone, err)
			}
		}
	}
	if err := oa.a.Write(ctx, start, nd); err != nil {
		return err
	}
	u.mu.Lock()
	u.res.Chunks[w.Zone]++
	u.mu.Unlock()
	return nil
}
