package main

import (
	"context"
	"fmt"

	icechunk "github.com/solomonsealed/icechunk-go"
	utmdb "github.com/solomonsealed/icechunk-utm"
)

// Build exactly one zone's pyramid per checkpoint. A completed zone's
// commit binds the native tag's snapshot, its initial layer baseline, and
// the expected branch tip. The whole-layer completion marker is itself a
// durable (empty) commit that makes ordinary future incremental overview
// rebuilds recognize the completed native snapshot.
func rebuildGlobalOverviews(ctx context.Context, db *utmdb.DB, p *ingestPlan, hash string, h history, progress *jobProgress) (*overviewProgress, error) {
	if h.overviewed {
		return nil, nil
	}
	if !h.nativeTag || len(h.completed) != len(p.Zones) {
		return nil, fmt.Errorf("native ingest must be tagged before global overviews")
	}
	out := &overviewProgress{Chunks: map[string]int{}}
	since := icechunk.AtSnapshot(h.layerID)
	for _, zone := range p.Zones {
		if h.overviewZones[zone] {
			progress.overview(zone, "skipped", 0, "")
			continue
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
		progress.overview(zone, "started", 0, "")
		res, err := db.RebuildOverviews(ctx, layerName, &utmdb.OverviewOptions{Zone: zone, Since: &since, NativeSnapshot: h.native, ExpectedSnapshot: h.final, Progress: progress.overviewCandidate})
		if err != nil {
			return out, err
		}
		h.final = res.Snapshot
		out.Chunks[zone.String()] = res.Chunks[zone]
		out.Snapshot = h.final.String()
		progress.overview(zone, "committed", res.Chunks[zone], h.final.String())
	}
	s, err := db.Repository().WritableSession(ctx, "main")
	if err != nil {
		return out, err
	}
	if s.SnapshotID() != h.final {
		return out, &icechunk.ConflictError{Branch: "main", Expected: h.final, Actual: s.SnapshotID()}
	}
	id, err := s.Commit(ctx, "complete overviews of "+layerName, &icechunk.CommitOptions{AllowEmpty: true, Metadata: map[string]any{
		"utm:overviews_of": layerName, "utm:overviews_base": h.native.String(), "utm:overviews_since": h.layerID.String(), "utm:overviews_complete": hash,
	}})
	if err != nil {
		return out, err
	}
	out.Snapshot = id.String()
	return out, nil
}
