package utmdb

import (
	"context"
	"fmt"

	icechunk "github.com/solomonsealed/icechunk-go"
)

// ForkScratch creates a scratch branch at the current main snapshot and
// returns that exact snapshot ID. Save it durably before starting work on
// scratch, then pass it to LandScratch when the work is ready. ForkScratch
// does not change db.Branch.
func (db *DB) ForkScratch(ctx context.Context, branch string) (icechunk.SnapshotID, error) {
	from, err := db.repo.LookupBranch(ctx, "main")
	if err != nil {
		return icechunk.SnapshotID{}, err
	}
	if err := db.repo.CreateBranch(ctx, branch, from); err != nil {
		return icechunk.SnapshotID{}, err
	}
	return from, nil
}

// LandScratch points main at a reviewed scratch snapshot, provided that
// scratchTip descends from (or is) from and main still points at from.
// Pass the saved result of ForkScratch as from. The caller should stop
// scratch writers and verify the proposed snapshot before landing it.
// Both snapshot IDs stay fixed throughout the operation.
//
// A scratch snapshot from another lineage is refused with ErrDiverged.
// If main moved, including during the landing, LandScratch returns
// icechunk.ErrConflict with the provider's *icechunk.ConflictError. The
// existing scratch references remain available for recovery.
func (db *DB) LandScratch(ctx context.Context, scratchTip, from icechunk.SnapshotID) error {
	if scratchTip == (icechunk.SnapshotID{}) || from == (icechunk.SnapshotID{}) {
		return fmt.Errorf("utmdb: scratch landing needs the scratch snapshot and the saved main snapshot")
	}
	for si, err := range db.repo.Ancestry(ctx, icechunk.AtSnapshot(scratchTip)) {
		if err != nil {
			return fmt.Errorf("utmdb: checking scratch ancestry: %w", err)
		}
		if si.ID == from {
			return db.repo.ResetBranchFrom(ctx, "main", scratchTip, from)
		}
	}
	return fmt.Errorf("%w: scratch snapshot %s does not descend from saved main snapshot %s", ErrDiverged, scratchTip, from)
}
