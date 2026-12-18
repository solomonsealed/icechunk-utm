package utmdb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/space"
)

const (
	// ingestAttr is the per-zone state on a layer's group in a zone.
	ingestAttr = "utm:ingest"
	// ingestKey and lockKey are the commit metadata of an ingest's commits.
	ingestKey = "utm:ingest"
	lockKey   = "utm:lock"
)

// IngestOptions describes an ingest. Source and Lock are required.
type IngestOptions struct {
	// Source names the source, path-safe as layer names are, such as
	// copernicus-dem-30.
	Source string
	// Lock pins exactly what the source is, as JSON: its files and their
	// checksums, say. It is stored once, as an object of its own at
	// LockKey(Source, hash), where hash is the hex SHA-256 of its bytes. Each
	// zone's state and commit name it by that hash, so a rerun with the same
	// lock skips the zones it finished.
	Lock []byte
	// Zones limits the ingest to some zones. Otherwise it is every zone the
	// source's bounds or coverage reach, each of which the layer has to use. A
	// source ingested by several calls, each limited to some zones, is tagged
	// by the call that finishes the last zone of the layer it reaches.
	Zones []space.Zone
	// ZoneConcurrency is the zones ingested at once, 1 if zero. Each commits on
	// its own, so different zones never conflict.
	ZoneConcurrency int
	// Concurrency is the chunks worked on at once in a zone, 1 if zero.
	Concurrency int
	// Progress reports successful candidate windows, attempts, skipped zones
	// and completed zone commits. It may be called concurrently by zone and
	// chunk workers. A nil callback is free of progress notifications.
	Progress func(IngestProgress)
	// Tag is cut at the branch's tip once every zone of the layer that the
	// source reaches is done, by this call or an earlier one:
	// ingest/<Source>/<date>, with today's date in UTC, if empty.
	Tag string
}

// IngestProgress describes a native ingest's progress. Phase is one of
// started, candidate, committed, skipped or retry. Candidate notifications
// count processed candidate windows in the attempt, even when no cells were
// populated. Only committed notifications name a durable snapshot.
type IngestProgress struct {
	Zone     space.Zone
	Phase    string
	Attempt  int
	Snapshot icechunk.SnapshotID
	Chunks   int
}

// An IngestResult says what an ingest did.
type IngestResult struct {
	// Lock is the lock's hash: the hex SHA-256 of its bytes.
	Lock string
	// Snapshots are the zones this run committed, one commit each.
	Snapshots map[space.Zone]icechunk.SnapshotID
	// Chunks counts the chunks written per zone.
	Chunks map[space.Zone]int
	// Skipped are the zones whose state already named the lock.
	Skipped []space.Zone
	// Tag is the tag cut once every zone was done, and Tagged the snapshot it
	// points at. Both are zero if the ingest didn't finish.
	Tag    string
	Tagged icechunk.SnapshotID
	// Remaining, after a call that returns no error, are the zones of the
	// layer that the source reaches and whose state at the tip doesn't name
	// the lock yet, such as those left out of IngestOptions.Zones. The tag
	// waits for them.
	Remaining []space.Zone
}

// ingestState is what a zone's state says of one source: the lock it was
// ingested from, and where to.
type ingestState struct {
	Lock     string   `json:"lock"`
	Variable string   `json:"variable"`
	At       []uint64 `json:"at,omitempty"`
	Chunks   int      `json:"chunks"`
}

func (st ingestState) same(o ingestState) bool {
	return st.Lock == o.Lock && st.Variable == o.Variable && slices.Equal(st.At, o.At)
}

// LockKey returns where a source's lock is stored, relative to the
// repository's root: sources/<source>/<hash>.lock.json.
func LockKey(source, hash string) string {
	return fmt.Sprintf("sources/%s/%s.lock.json", source, hash)
}

// Ingest loads a source into a layer natively, one commit per zone, a few
// zones at once. Update commits once across every zone it touches, which suits
// jobs but not a global source: here a crash loses at most the zones in
// progress.
//
// Each zone's commit also records, on the layer's group in that zone (which
// chunk writes don't touch), the state of the ingest: the source's lock hash,
// its variable and index. A rerun skips the zones whose state names the same
// lock, so a failed ingest resumes where it stopped. The lock itself is an
// object of its own, and commit metadata holds only its hash: every commit
// rewrites the repo object, which keeps all of it.
//
// Once every zone of the layer that the source reaches is done, Ingest tags the
// branch's tip. Those zones can be done by several calls, each limited to some
// of them by IngestOptions.Zones: the call that finishes the last one tags the
// tip, and the others report the zones that remain. Overviews aren't
// touched: rebuild them with RebuildOverviews, then cut a release tag such as
// v2026.12 at that commit.
func (db *DB) Ingest(ctx context.Context, p Patch, opts *IngestOptions) (*IngestResult, error) {
	if opts == nil || opts.Source == "" || len(opts.Lock) == 0 {
		return nil, errors.New("utmdb: an ingest needs a source and its lock")
	}
	if !layerName.MatchString(opts.Source) {
		return nil, fmt.Errorf("utmdb: source name %q", opts.Source)
	}
	if !json.Valid(opts.Lock) {
		return nil, fmt.Errorf("utmdb: the lock of %q isn't JSON", opts.Source)
	}
	sum := sha256.Sum256(opts.Lock)
	hash := hex.EncodeToString(sum[:])
	res := &IngestResult{Lock: hash, Snapshots: map[space.Zone]icechunk.SnapshotID{}, Chunks: map[space.Zone]int{}}

	// Plan from the tip: the zones the source reaches, and those already done.
	s, err := db.repo.ReadonlySession(ctx, icechunk.AtBranch(db.Branch))
	if err != nil {
		return nil, err
	}
	l, err := loadLayer(s, p.Layer)
	if err != nil {
		return nil, err
	}
	u, err := newPatchRun(s, l, p, nil)
	if err != nil {
		return nil, err
	}
	if _, err := u.plan(ctx); err != nil {
		return nil, err
	}
	want := ingestState{Lock: hash, Variable: u.variable, At: p.At}
	// A sparse source may produce many non-overlapping windows in one zone.
	// Plan and commit them together, as we do for a rectangular source.
	byZone := map[space.Zone][]space.Window{}
	for _, w := range u.windows {
		byZone[w.Zone] = append(byZone[w.Zone], w)
	}
	// reach is every zone of the layer the source reaches, which the tag waits
	// for whatever opts.Zones holds.
	var reach []space.Zone
	var todo []ingestZonePlan
	for _, zone := range space.Zones() {
		windows := byZone[zone]
		if len(windows) > 0 && l.hasZone(zone) {
			reach = append(reach, zone)
		}
		if len(windows) == 0 || (opts.Zones != nil && !slices.Contains(opts.Zones, zone)) {
			continue
		}
		if !l.hasZone(zone) {
			return nil, fmt.Errorf("%w: the source reaches %s, which %q doesn't use (or limit IngestOptions.Zones)", ErrZone, zone, l.Name)
		}
		if st, err := zoneState(s, l.Name, zone, opts.Source); err != nil {
			return nil, err
		} else if st.same(want) {
			res.Skipped = append(res.Skipped, zone)
			continue
		}
		todo = append(todo, ingestZonePlan{zone: zone, level: l.native, chunk: u.chunk, windows: windows})
	}
	tag := opts.Tag
	if tag == "" {
		tag = fmt.Sprintf("ingest/%s/%s", opts.Source, time.Now().UTC().Format(time.DateOnly))
	}
	// Older versions could create this tag for an incomplete subset of this
	// ingest. Refuse that partial tag before writing more zones, so the caller
	// can resume with a new completion tag without moving the historical one.
	if tagged, err := db.repo.LookupTag(ctx, tag); err == nil {
		left, err := db.notDone(ctx, tagged, l.Name, opts.Source, want, reach)
		if err != nil {
			return nil, err
		}
		if len(left) > 0 && len(left) < len(reach) {
			return nil, fmt.Errorf("utmdb: tag %s marks an incomplete ingest of %s; specify a new completion tag: %w", tag, opts.Source, icechunk.ErrAlreadyExists)
		}
	} else if !errors.Is(err, icechunk.ErrRefNotFound) {
		return nil, err
	}
	slices.Sort(res.Skipped)
	if opts.Progress != nil {
		for _, z := range res.Skipped {
			opts.Progress(IngestProgress{Zone: z, Phase: "skipped"})
		}
	}

	// The lock first, so every state names a lock that exists.
	if err := db.putLock(ctx, LockKey(opts.Source, hash), opts.Lock); err != nil {
		return nil, err
	}
	if err := db.ingestZones(ctx, p, opts, want, todo, res); err != nil {
		return res, err
	}

	// The source is done once the tip names the lock in every zone it reaches:
	// zones left out of opts.Zones may be done by an earlier call, or not yet.
	tip, err := db.repo.LookupBranch(ctx, db.Branch)
	if err != nil {
		return res, err
	}
	if res.Remaining, err = db.notDone(ctx, tip, l.Name, opts.Source, want, reach); err != nil || res.Remaining != nil {
		return res, err
	}
	err = db.repo.CreateTag(ctx, tag, tip)
	if errors.Is(err, icechunk.ErrAlreadyExists) {
		// A rerun of a finished ingest: the tag stands if it marks this one.
		if tip, err = db.repo.LookupTag(ctx, tag); err == nil {
			err = db.checkTag(ctx, tag, tip, l.Name, opts.Source, want, reach)
		}
	}
	if err != nil {
		return res, err
	}
	res.Tag, res.Tagged = tag, tip
	return res, nil
}

// putLock stores a lock unless it is there. Its key holds its hash, so an
// object already at the key is the same lock.
func (db *DB) putLock(ctx context.Context, key string, lock []byte) error {
	w, ok := db.repo.Storage().(storage.Writer)
	if !ok {
		return fmt.Errorf("utmdb: can't store %s: %w", key, icechunk.ErrReadOnlyStorage)
	}
	old, err := w.Get(ctx, key, nil)
	switch {
	case err == nil:
		if !bytes.Equal(old, lock) {
			return fmt.Errorf("utmdb: %s holds something else", key)
		}
		return nil
	case !errors.Is(err, storage.ErrNotFound):
		return err
	}
	_, err = w.Put(ctx, key, lock, nil)
	return err
}

// ingestZonePlan retains the layout at planning time, and every candidate
// window for one zone. Reopening a branch at retry time must still see that
// layout so a plan made for an old array cannot be applied to a new one.
type ingestZonePlan struct {
	zone    space.Zone
	level   space.Level
	chunk   uint64
	windows []space.Window
}

func (p ingestZonePlan) check(l *layerInfo) error {
	if !l.hasZone(p.zone) {
		return fmt.Errorf("%w: %s in %q", ErrZone, p.zone, l.Name)
	}
	if p.level != l.native || p.chunk != l.SpatialChunk {
		return fmt.Errorf("utmdb: layer %q layout changed after ingest planning", l.Name)
	}
	if len(p.windows) == 0 {
		return fmt.Errorf("utmdb: empty ingest plan for zone %s", p.zone)
	}
	rows, cols := (space.Layout{Zone: p.zone, Level: p.level}).Shape()
	for _, w := range p.windows {
		if w.Zone != p.zone || w.Level != p.level || w.Rows == 0 || w.Cols == 0 ||
			w.Row >= rows || w.Col >= cols || w.Rows > rows-w.Row || w.Cols > cols-w.Col {
			return fmt.Errorf("utmdb: invalid ingest window %+v for zone %s, level %s", w, p.zone, p.level)
		}
	}
	return nil
}

// ingestZones ingests zones a few at a time. The first failure stops the
// rest, and zones already committed stay committed.
func (db *DB) ingestZones(ctx context.Context, p Patch, opts *IngestOptions, want ingestState, todo []ingestZonePlan, res *IngestResult) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var mu sync.Mutex
	zones := make(chan ingestZonePlan)
	var wg sync.WaitGroup
	for range max(opts.ZoneConcurrency, 1) {
		wg.Go(func() {
			for plan := range zones {
				if ctx.Err() != nil {
					continue
				}
				id, chunks, skipped, err := db.ingestZone(ctx, p, opts, want, plan)
				if err != nil {
					cancel(fmt.Errorf("utmdb: ingest of %s, zone %s: %w", opts.Source, plan.zone, err))
					continue
				}
				mu.Lock()
				if skipped {
					res.Skipped = append(res.Skipped, plan.zone)
				} else {
					res.Snapshots[plan.zone], res.Chunks[plan.zone] = id, chunks
				}
				mu.Unlock()
			}
		})
	}
send:
	for _, plan := range todo {
		select {
		case zones <- plan:
		case <-ctx.Done():
			break send
		}
	}
	close(zones)
	wg.Wait()
	slices.Sort(res.Skipped)
	return context.Cause(ctx)
}

// ingestZone writes one zone's windows and its state in one commit, re-running
// from the new tip after a conflict. It skips a zone another run finished.
func (db *DB) ingestZone(ctx context.Context, p Patch, opts *IngestOptions, want ingestState, plan ingestZonePlan) (icechunk.SnapshotID, int, bool, error) {
	for attempt := 1; ; attempt++ {
		if opts.Progress != nil {
			opts.Progress(IngestProgress{Zone: plan.zone, Phase: "started", Attempt: attempt})
		}
		id, chunks, skipped, err := db.ingestZoneOnce(ctx, p, opts, want, plan, attempt)
		if err == nil {
			if opts.Progress != nil {
				phase := "committed"
				if skipped {
					phase = "skipped"
				}
				opts.Progress(IngestProgress{Zone: plan.zone, Phase: phase, Attempt: attempt, Snapshot: id, Chunks: chunks})
			}
			return id, chunks, skipped, nil
		}
		if !errors.Is(err, icechunk.ErrConflict) || attempt == maxAttempts {
			return id, chunks, skipped, err
		}
		if opts.Progress != nil {
			opts.Progress(IngestProgress{Zone: plan.zone, Phase: "retry", Attempt: attempt})
		}
		if err := backoff(ctx, attempt); err != nil {
			return icechunk.SnapshotID{}, 0, false, err
		}
	}
}

func (db *DB) ingestZoneOnce(ctx context.Context, p Patch, opts *IngestOptions, want ingestState, plan ingestZonePlan, attempt int) (icechunk.SnapshotID, int, bool, error) {
	s, err := db.repo.WritableSession(ctx, db.Branch)
	if err != nil {
		return icechunk.SnapshotID{}, 0, false, err
	}
	l, err := loadLayer(s, p.Layer)
	if err != nil {
		return icechunk.SnapshotID{}, 0, false, err
	}
	if err := plan.check(l); err != nil {
		return icechunk.SnapshotID{}, 0, false, err
	}
	if st, err := zoneState(s, l.Name, plan.zone, opts.Source); err != nil {
		return icechunk.SnapshotID{}, 0, false, err
	} else if st.same(want) {
		return icechunk.SnapshotID{}, 0, true, nil
	}
	r := &Result{Chunks: map[space.Zone]int{}}
	u, err := newPatchRun(s, l, p, r)
	if err != nil {
		return icechunk.SnapshotID{}, 0, false, err
	}
	u.windows = plan.windows
	if opts.Progress != nil {
		u.onWindow = func() { opts.Progress(IngestProgress{Zone: plan.zone, Phase: "candidate", Attempt: attempt}) }
	}
	if err := u.run(ctx, opts.Concurrency); err != nil {
		return icechunk.SnapshotID{}, 0, false, err
	}
	chunks := r.Chunks[plan.zone]
	st := want
	st.Chunks = chunks
	if err := setZoneState(ctx, s, l.Name, plan.zone, opts.Source, st); err != nil {
		return icechunk.SnapshotID{}, 0, false, err
	}
	md := map[string]any{ingestKey: opts.Source, lockKey: want.Lock}
	if p.AssumeFrame != "" {
		md[assumedKey] = []string{p.AssumeFrame}
	}
	if f := frameRecord(p.Source.Frame()); f != nil {
		md[frameKey] = []map[string]any{f}
	}
	if raw, err := json.Marshal(md); err != nil {
		return icechunk.SnapshotID{}, 0, false, err
	} else if len(raw) > maxMetadata {
		return icechunk.SnapshotID{}, 0, false, fmt.Errorf("%w: %d bytes, over %d", ErrMetadata, len(raw), maxMetadata)
	}
	msg := fmt.Sprintf("ingest %s into %s, zone %s: %d chunks", opts.Source, l.Name, plan.zone, chunks)
	id, err := s.Commit(ctx, msg, &icechunk.CommitOptions{Rebase: true, Metadata: md})
	return id, chunks, false, err
}

// zoneState returns what a zone's state says of a source: zero if nothing.
func zoneState(s *icechunk.Session, layer string, z space.Zone, source string) (ingestState, error) {
	attrs, err := s.Attributes(fmt.Sprintf("/%s/%s", z, layer))
	if err != nil {
		return ingestState{}, err
	}
	raw, err := json.Marshal(attrs[ingestAttr])
	if err != nil {
		return ingestState{}, err
	}
	var states map[string]ingestState
	if err := json.Unmarshal(raw, &states); err != nil {
		return ingestState{}, fmt.Errorf("utmdb: %s of %s in zone %s: %w", ingestAttr, layer, z, err)
	}
	return states[source], nil
}

// setZoneState sets a source's entry in a zone's state, keeping every other
// attribute of the layer's group in that zone as it is.
func setZoneState(ctx context.Context, s *icechunk.Session, layer string, z space.Zone, source string, st ingestState) error {
	path := fmt.Sprintf("/%s/%s", z, layer)
	n, err := s.Node(path)
	if err != nil {
		return err
	}
	var doc, attrs map[string]json.RawMessage
	if err := json.Unmarshal(n.ZarrMetadata, &doc); err != nil {
		return err
	}
	if raw, ok := doc["attributes"]; ok {
		if err := json.Unmarshal(raw, &attrs); err != nil {
			return err
		}
	}
	if attrs == nil {
		attrs = map[string]json.RawMessage{}
	}
	states := map[string]ingestState{}
	if raw, ok := attrs[ingestAttr]; ok {
		if err := json.Unmarshal(raw, &states); err != nil {
			return fmt.Errorf("utmdb: %s of %s in zone %s: %w", ingestAttr, layer, z, err)
		}
	}
	states[source] = st
	if attrs[ingestAttr], err = json.Marshal(states); err != nil {
		return err
	}
	if doc["attributes"], err = json.Marshal(attrs); err != nil {
		return err
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return s.SetMetadata(ctx, path, b)
}

// notDone returns the zones whose state at snapshot id doesn't name the
// ingest want of source, in the order given: nil if there are none.
func (db *DB) notDone(ctx context.Context, id icechunk.SnapshotID, layer, source string, want ingestState, zones []space.Zone) ([]space.Zone, error) {
	s, err := db.repo.ReadonlySession(ctx, icechunk.AtSnapshot(id))
	if err != nil {
		return nil, err
	}
	var left []space.Zone
	for _, z := range zones {
		st, err := zoneState(s, layer, z, source)
		if err != nil {
			return nil, err
		}
		if !st.same(want) {
			left = append(left, z)
		}
	}
	return left, nil
}

// checkTag checks that an existing tag marks this ingest done: every zone of
// the layer the source reaches names the lock there.
func (db *DB) checkTag(ctx context.Context, tag string, id icechunk.SnapshotID, layer, source string, want ingestState, reach []space.Zone) error {
	left, err := db.notDone(ctx, id, layer, source, want, reach)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("utmdb: tag %s exists, and marks another ingest of %s in zone %s: %w", tag, source, left[0], icechunk.ErrAlreadyExists)
	}
	return nil
}
