package utmdb

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
)

// ErrDiverged means a promotion's target has history its staging repository
// doesn't: a commit, branch or tag of its own, or another first snapshot. Or
// the two differ in config or feature flags, which staging must not change.
// Promoting would drop the target's history or settings, so nothing is
// promoted. LandScratch also returns ErrDiverged for a scratch snapshot
// outside the saved main snapshot's lineage.
var ErrDiverged = errors.New("utmdb: target has diverged from staging")

// PromoteOptions tunes Promote.
type PromoteOptions struct {
	// Concurrency is the objects copied at once. 16 if zero.
	Concurrency int
}

// A Promotion says what Promote did.
type Promotion struct {
	// Copied counts the objects copied, and Present those the target held
	// already, from an earlier promotion or one that was interrupted.
	Copied, Present int
	// AlreadyPromoted reports that the target's repo object already was
	// staging's. Missing ingest locks may still have been copied.
	AlreadyPromoted bool
}

// promoted are the prefixes Promote copies, in this order. An object refers
// only to objects of the prefixes before its own, so none reaches the target
// before what it refers to: a snapshot's manifests and chunks are there before
// it is, even for a reader that opens it by id, and so are the ingest locks its
// zones' states name. Under sources/, only those locks are copied. The repo
// object goes last.
var promoted = []string{sourcesPrefix, "chunks/", "manifests/", "transactions/", "snapshots/", "overwritten/"}

// sourcesPrefix holds the locks Ingest stores, at LockKey(source, hash).
const sourcesPrefix = "sources/"

const repoKey = "repo"

// promoteTries is how many times Promote tries to replace the target's repo
// object while other writers change it without diverging from staging.
const promoteTries = 5

// Promote copies the Icechunk repository in staging to target, object by
// object and unchanged, so that its snapshot ids, branches and tags survive.
// The target is empty, or holds an earlier state of the same repository:
// staging was copied from it, with Promote, and has only added to it since.
// A target with history of its own is refused with ErrDiverged, also when that
// history is committed while Promote runs, and is left as it was. So is one
// whose config or feature flags aren't staging's: change them on the target,
// before staging is copied from it or after a promotion, never in staging.
// The target takes staging's operations log, which continues its own.
//
// It copies the ingest locks, chunks, manifests, transaction logs and
// snapshots that the target lacks, then the copies of earlier repo objects
// that hold the operations log, and replaces the target's repo object last,
// with a conditional write, after keeping a copy of it as the spec requires.
// Until then, readers of the target see what they saw before. Promote never
// rewrites or deletes an object, so a promotion that failed can run again, and
// copies only what it hadn't.
//
// Both repositories are spec v2 and online, and the target may be empty.
// staging must be listable, and the target listable and writable. Neither
// may be expired or garbage collected while Promote runs. Everything under
// staging's prefixes is copied, garbage included, except that only the locks
// are copied from sources/. Virtual chunks are not, since they live outside
// the repository, and neither is anything else at staging's root, such as the
// file a local storage takes to serialize its writes.
func Promote(ctx context.Context, target, staging storage.Storage, opts *PromoteOptions) (*Promotion, error) {
	tw, ok := target.(storage.Writer)
	if !ok {
		return nil, fmt.Errorf("utmdb: the promotion's target %T can't be written", target)
	}
	tl, ok := target.(storage.Lister)
	if !ok {
		return nil, fmt.Errorf("utmdb: the promotion's target %T can't be listed", target)
	}
	sl, ok := staging.(storage.Lister)
	if !ok {
		return nil, fmt.Errorf("utmdb: staging %T can't be listed", staging)
	}
	n := 16
	if opts != nil && opts.Concurrency > 0 {
		n = opts.Concurrency
	}

	// staging's repo object is read before its objects are listed. Everything
	// it refers to was written before it, so the listing holds all of it.
	repo, err := staging.Get(ctx, repoKey, nil)
	if err != nil {
		return nil, fmt.Errorf("utmdb: reading staging's repo object: %w", err)
	}
	src, err := repoInfo(ctx, repo, "staging")
	if err != nil {
		return nil, err
	}
	old, version, err := readTarget(ctx, tw, tl)
	if err != nil {
		return nil, err
	}
	res := &Promotion{AlreadyPromoted: old != nil && bytes.Equal(old, repo)}
	prefixes := promoted
	if res.AlreadyPromoted {
		// Targets promoted by older versions might already have the repo object
		// and its snapshots but lack the source locks those snapshots refer to.
		prefixes = []string{sourcesPrefix}
	} else if err := promotable(ctx, old, src); err != nil {
		return nil, err
	}
	for _, prefix := range prefixes {
		have, err := tl.List(ctx, prefix)
		if err != nil {
			return nil, err
		}
		held := make(map[string]bool, len(have))
		for _, k := range have {
			held[k] = true
		}
		keys, err := sl.List(ctx, prefix)
		if err != nil {
			return nil, err
		}
		var todo []string
		for _, k := range keys {
			if prefix == sourcesPrefix && !isLockKey(k) {
				continue
			}
			if held[k] {
				res.Present++
			} else {
				todo = append(todo, k)
			}
		}
		if err := copyObjects(ctx, tw, staging, todo, n); err != nil {
			return nil, err
		}
		res.Copied += len(todo)
	}
	if res.AlreadyPromoted {
		return res, nil
	}

	for try := 1; ; try++ {
		put := &storage.PutOptions{IfNotExists: true}
		if old != nil {
			// The spec has every writer keep the repo object it replaces.
			if _, err := tw.Put(ctx, backupName(time.Now()), old, nil); err != nil {
				return nil, fmt.Errorf("utmdb: keeping the target's repo object: %w", err)
			}
			put = &storage.PutOptions{IfMatch: version}
		}
		_, err := tw.Put(ctx, repoKey, repo, put)
		if err == nil {
			return res, nil
		}
		if !errors.Is(err, storage.ErrPreconditionFailed) || try == promoteTries {
			return nil, fmt.Errorf("utmdb: writing the target's repo object: %w", err)
		}
		// Another writer changed the target, or this write landed and its
		// answer was lost.
		if old, version, err = readTarget(ctx, tw, tl); err != nil {
			return nil, err
		}
		if old != nil && bytes.Equal(old, repo) {
			return res, nil
		}
		if err := promotable(ctx, old, src); err != nil {
			return nil, err
		}
	}
}

// isLockKey reports whether key is where Ingest stores a lock: LockKey(source,
// hash), with a source name and the hex SHA-256 of the lock. Nothing else
// under sources/ is the repository's.
func isLockKey(key string) bool {
	rest, ok := strings.CutPrefix(key, sourcesPrefix)
	if !ok {
		return false
	}
	source, file, ok := strings.Cut(rest, "/")
	if !ok || !layerName.MatchString(source) {
		return false
	}
	hash, ok := strings.CutSuffix(file, ".lock.json")
	if !ok || len(hash) != hex.EncodedLen(sha256.Size) {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

// readTarget returns the target's repo object and its version, or nil if the
// target holds no repository yet.
func readTarget(ctx context.Context, tw storage.Writer, tl storage.Lister) ([]byte, string, error) {
	old, version, err := tw.GetVersion(ctx, repoKey)
	if err == nil {
		return old, version, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return nil, "", fmt.Errorf("utmdb: reading the target's repo object: %w", err)
	}
	refs, err := tl.List(ctx, "refs/")
	if err != nil {
		return nil, "", err
	}
	if len(refs) > 0 {
		return nil, "", errors.New("utmdb: the promotion's target is a spec v1 repository")
	}
	return nil, "", nil
}

// repoInfo decodes a repo object, as icechunk-go reads one, and checks that its
// repository takes writes.
func repoInfo(ctx context.Context, raw []byte, which string) (*icechunk.RepoInfo, error) {
	repo, err := icechunk.Open(ctx, storage.NewMemory(map[string][]byte{repoKey: raw}), nil)
	if err != nil {
		return nil, fmt.Errorf("utmdb: %s's repo object: %w", which, err)
	}
	info, err := repo.RepoInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("utmdb: %s's repo object: %w", which, err)
	}
	if info.Status.Availability != "online" {
		return nil, fmt.Errorf("%w: %s is %s", icechunk.ErrRepositoryNotOnline, which, info.Status.Availability)
	}
	return info, nil
}

// promotable checks that replacing the target's repo object, old, with
// staging's loses nothing: staging lists every snapshot the target does, the
// same, each of the target's branches is where staging's is or behind it, and
// its tags are staging's. The two must also have the same config and feature
// flags. An empty target is promotable.
func promotable(ctx context.Context, old []byte, src *icechunk.RepoInfo) error {
	if old == nil {
		return nil
	}
	dst, err := repoInfo(ctx, old, "the target")
	if err != nil {
		return err
	}
	snaps := make(map[icechunk.SnapshotID]icechunk.SnapshotInfo, len(src.Snapshots))
	for _, s := range src.Snapshots {
		snaps[s.ID] = s
	}
	for _, t := range dst.Snapshots {
		s, ok := snaps[t.ID]
		if !ok {
			return fmt.Errorf("%w: snapshot %s (%q) isn't in staging", ErrDiverged, t.ID, t.Message)
		}
		// The first snapshot's id is the same in every repository: its time
		// tells two apart.
		if !sameID(t.ParentID, s.ParentID) || !t.FlushedAt.Equal(s.FlushedAt) || t.Message != s.Message {
			return fmt.Errorf("%w: snapshot %s isn't staging's", ErrDiverged, t.ID)
		}
	}
	for name, id := range dst.Branches {
		tip, ok := src.Branches[name]
		if !ok {
			return fmt.Errorf("%w: branch %s isn't in staging", ErrDiverged, name)
		}
		if !descends(snaps, tip, id) {
			return fmt.Errorf("%w: branch %s is at %s, which staging's %s doesn't descend from", ErrDiverged, name, id, tip)
		}
	}
	for name, id := range dst.Tags {
		if got, ok := src.Tags[name]; !ok || got != id {
			return fmt.Errorf("%w: tag %s isn't staging's", ErrDiverged, name)
		}
	}
	for _, name := range dst.DeletedTags {
		if !slices.Contains(src.DeletedTags, name) {
			return fmt.Errorf("%w: tag %s was deleted on the target", ErrDiverged, name)
		}
	}
	if !reflect.DeepEqual(dst.Config, src.Config) {
		return fmt.Errorf("%w: staging's config isn't the target's", ErrDiverged)
	}
	if !sameFlags(dst.EnabledFeatureFlags, src.EnabledFeatureFlags) || !sameFlags(dst.DisabledFeatureFlags, src.DisabledFeatureFlags) {
		return fmt.Errorf("%w: staging enables feature flags %v and disables %v, the target %v and %v", ErrDiverged,
			src.EnabledFeatureFlags, src.DisabledFeatureFlags, dst.EnabledFeatureFlags, dst.DisabledFeatureFlags)
	}
	return nil
}

func sameID(a, b *icechunk.SnapshotID) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// sameFlags reports whether two lists of feature flags hold the same flags.
func sameFlags(a, b []uint16) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// descends reports whether snapshot id is from or descends from it.
func descends(snaps map[icechunk.SnapshotID]icechunk.SnapshotInfo, id, from icechunk.SnapshotID) bool {
	for range len(snaps) + 1 {
		if id == from {
			return true
		}
		s, ok := snaps[id]
		if !ok || s.ParentID == nil {
			return false
		}
		id = *s.ParentID
	}
	return false
}

// copyObjects copies keys from staging to the target unchanged, n at a time.
func copyObjects(ctx context.Context, tw storage.Writer, staging storage.Storage, keys []string, n int) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	tasks := make(chan string)
	var wg sync.WaitGroup
	for range min(n, len(keys)) {
		wg.Go(func() {
			for key := range tasks {
				if ctx.Err() != nil {
					continue
				}
				data, err := staging.Get(ctx, key, nil)
				if err == nil {
					_, err = tw.Put(ctx, key, data, nil)
				}
				if err != nil {
					cancel(fmt.Errorf("utmdb: copying %s: %w", key, err))
				}
			}
		})
	}
send:
	for _, key := range keys {
		select {
		case tasks <- key:
		case <-ctx.Done():
			break send
		}
	}
	close(tasks)
	wg.Wait()
	return context.Cause(ctx)
}

// backupName names a copy of a replaced repo object as the spec does: the
// milliseconds from t to 3000-01-01, so that the newest lists first, and 12
// random bytes.
func backupName(t time.Time) string {
	var id icechunk.ObjectID12
	rand.Read(id[:])
	return fmt.Sprintf("overwritten/repo.%014d.%s", 32503680000000-t.UnixMilli(), id)
}
