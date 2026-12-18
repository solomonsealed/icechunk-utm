package main

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
)

const maxMetadata = 128 << 20

type report struct {
	Version          int               `json:"version"`
	FullGrid         bool              `json:"full_62_zone_layout"`
	NativeRef        string            `json:"native_ref"`
	FinalRef         string            `json:"final_ref"`
	Layout           layerLayout       `json:"layout"`
	MissingZones     []string          `json:"missing_zones"`
	Retained         retainedReport    `json:"retained"`
	Native           snapshotReport    `json:"native"`
	Final            snapshotReport    `json:"final"`
	Lock             lockReport        `json:"source_lock"`
	History          historyReport     `json:"history"`
	Samples          []readSample      `json:"pinned_final_reads"`
	SourceComparison *sourceComparison `json:"direct_source_comparison,omitempty"`
}

func resolveImmutable(ctx context.Context, repo *icechunk.Repository, ref string) (icechunk.SnapshotID, error) {
	if name, ok := strings.CutPrefix(ref, "tag:"); ok {
		return repo.LookupTag(ctx, name)
	}
	if value, ok := strings.CutPrefix(ref, "snapshot:"); ok {
		id, err := icechunk.ParseSnapshotID(value)
		if err != nil {
			return icechunk.SnapshotID{}, err
		}
		return repo.Resolve(ctx, icechunk.AtSnapshot(id))
	}
	if id, err := icechunk.ParseSnapshotID(ref); err == nil {
		return repo.Resolve(ctx, icechunk.AtSnapshot(id))
	}
	// A bare non-ID is exclusively a tag, never a mutable branch.
	return repo.LookupTag(ctx, ref)
}

func sameNative(native, final snapshotReport) error {
	for path, n := range native.nativeNodes {
		f := final.nativeNodes[path]
		if f == nil || !reflect.DeepEqual(n, f) {
			return fmt.Errorf("native array changed after native snapshot: %s", path)
		}
	}
	for i, zone := range native.Zones {
		if !reflect.DeepEqual(zone.Ingest, final.Zones[i].Ingest) {
			return fmt.Errorf("ingest lock state changed after native snapshot in zone %s", zone.Zone)
		}
		for i, lv := range zone.Levels {
			if i > 0 && lv.StoredChunks != 0 {
				return fmt.Errorf("native snapshot already contains overview chunks in zone %s/%s", zone.Zone, lv.Level)
			}
		}
	}
	return nil
}

func inspect(ctx context.Context, path, nativeRef, finalRef string, metadataOnly bool, comparison *sourceOptions) (*report, error) {
	release, err := lockCompletedRun(path)
	if err != nil {
		return nil, err
	}
	defer release()
	disk, err := collectInventory(ctx, path)
	if err != nil {
		return nil, err
	}
	st := localReader{local: storage.NewLocal(path)}
	opts := &icechunk.Options{MaxMetadataSize: maxMetadata, CacheBytes: 64 << 20}
	repo, err := icechunk.Open(ctx, st, opts)
	if err != nil {
		return nil, err
	}
	nativeID, err := resolveImmutable(ctx, repo, nativeRef)
	if err != nil {
		return nil, fmt.Errorf("native reference: %w", err)
	}
	finalID, err := resolveImmutable(ctx, repo, finalRef)
	if err != nil {
		return nil, fmt.Errorf("final reference: %w", err)
	}
	native, err := repo.ReadonlySession(ctx, icechunk.AtSnapshot(nativeID))
	if err != nil {
		return nil, err
	}
	final, err := repo.ReadonlySession(ctx, icechunk.AtSnapshot(finalID))
	if err != nil {
		return nil, err
	}
	if native.Snapshot().ID() != nativeID || final.Snapshot().ID() != finalID {
		return nil, fmt.Errorf("snapshot file ID differs from requested identity")
	}
	layout, err := inspectLayout(native)
	if err != nil {
		return nil, err
	}
	finalLayout, err := inspectLayout(final)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(layout, finalLayout) {
		return nil, fmt.Errorf("layer layout changed after native snapshot")
	}
	r := &report{Version: 1, FullGrid: len(layout.Zones) == 62, NativeRef: nativeRef, FinalRef: finalRef,
		Layout: layout, Retained: disk.report, Samples: []readSample{}, MissingZones: []string{}}
	if r.Native, err = scanSnapshot(ctx, native, layout, disk, false); err != nil {
		return nil, fmt.Errorf("native snapshot: %w", err)
	}
	if r.Final, err = scanSnapshot(ctx, final, layout, disk, true); err != nil {
		return nil, fmt.Errorf("final snapshot: %w", err)
	}
	for _, z := range r.Final.Zones {
		if !z.Declared {
			r.MissingZones = append(r.MissingZones, z.Zone)
		}
	}
	if err := sameNative(r.Native, r.Final); err != nil {
		return nil, err
	}
	if r.Lock, err = verifyLock(ctx, st, disk, r.Native, layout); err != nil {
		return nil, err
	}
	if r.Lock.FullCatalog != nil {
		for i, z := range r.Final.Zones {
			for _, lv := range z.Levels {
				if lv.StoredChunks > r.Lock.FullCatalog.Candidates[i].Levels[lv.Level] {
					return nil, fmt.Errorf("stored chunk count exceeds approved candidate bound for %s/%s", z.Zone, lv.Level)
				}
			}
		}
	}
	if r.History, err = verifyHistory(ctx, repo, disk, nativeID, finalID, r.Lock, r.Native); err != nil {
		return nil, err
	}
	if !metadataOnly {
		r.Samples, err = sampleReads(ctx, st, opts, finalID, layout, r.Final)
		if err != nil {
			return nil, err
		}
	}
	if comparison != nil {
		r.SourceComparison, err = compareSources(ctx, st, opts, finalID, r, *comparison)
		if err != nil {
			return nil, err
		}
	}
	return r, nil
}
