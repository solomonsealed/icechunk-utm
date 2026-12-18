package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/space"
)

const maxLockBytes = 64 << 20

type candidateZone struct {
	Zone   string            `json:"zone"`
	Levels map[string]uint64 `json:"levels"`
}

type fullPlanInfo struct {
	CatalogSHA     string          `json:"catalog_sha256"`
	DownloadsSHA   string          `json:"downloads_sha256"`
	Tiles          int             `json:"tiles"`
	CatalogBytes   uint64          `json:"catalog_bytes"`
	DownloadsBytes uint64          `json:"downloads_bytes"`
	ChunkCells     uint64          `json:"chunk_cells"`
	SourceBytes    uint64          `json:"source_bytes"`
	LayerZones     []string        `json:"layer_zones"`
	Candidates     []candidateZone `json:"candidates_by_zone"`
}

type lockReport struct {
	Source          string        `json:"source"`
	SHA256          string        `json:"sha256"`
	Key             string        `json:"key"`
	Bytes           uint64        `json:"bytes"`
	CommittedZones  []string      `json:"committed_zones"`
	PlanFileMatches bool          `json:"plan_file_matches"`
	PlanVersion     string        `json:"plan_version,omitempty"`
	FullCatalog     *fullPlanInfo `json:"full_catalog,omitempty"`
}

func sha(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func validSHA(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && s == hex.EncodeToString(b)
}

func safeSource(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func checkedZones(zones []string) ([]string, error) {
	out := slices.Clone(zones)
	slices.Sort(out)
	for i, name := range out {
		z, err := space.ParseZone(name)
		if err != nil || z.String() != name || (i > 0 && out[i-1] == name) {
			return nil, fmt.Errorf("invalid or duplicate lock zone %q", name)
		}
	}
	return out, nil
}

func verifyLock(ctx context.Context, st storage.Storage, disk *inventory, native snapshotReport, layout layerLayout) (lockReport, error) {
	out := lockReport{CommittedZones: []string{}}
	for _, z := range native.Zones {
		if z.Ingest == nil {
			continue
		}
		if !safeSource(z.Ingest.Source) || !validSHA(z.Ingest.Lock) {
			return out, fmt.Errorf("invalid source identity in zone %s", z.Zone)
		}
		if out.Source == "" {
			out.Source, out.SHA256 = z.Ingest.Source, z.Ingest.Lock
		}
		if out.Source != z.Ingest.Source || out.SHA256 != z.Ingest.Lock {
			return out, fmt.Errorf("zone %s names a different native source lock", z.Zone)
		}
		out.CommittedZones = append(out.CommittedZones, z.Zone)
	}
	if out.Source == "" {
		return out, fmt.Errorf("native snapshot has no committed source lock")
	}
	out.Key = utmdb.LockKey(out.Source, out.SHA256)
	size, err := disk.require(out.Key)
	if err != nil || size > maxLockBytes {
		return out, fmt.Errorf("missing or oversized source lock %s: %v", out.Key, err)
	}
	raw, err := st.Get(ctx, out.Key, nil)
	if err != nil || uint64(len(raw)) != size || sha(raw) != out.SHA256 || !json.Valid(raw) {
		return out, fmt.Errorf("source lock bytes/hash invalid: %v", err)
	}
	out.Bytes = size
	if layout.PlanSHA != "" && layout.PlanSHA != out.SHA256 {
		return out, fmt.Errorf("layer provenance plan hash differs from source lock")
	}
	if markerSize, ok := disk.files[planFile]; ok {
		if markerSize != size {
			return out, fmt.Errorf("local plan marker size differs from source lock")
		}
		marker, err := st.Get(ctx, planFile, nil)
		if err != nil || !bytes.Equal(marker, raw) {
			return out, fmt.Errorf("local plan marker differs from source lock: %v", err)
		}
		out.PlanFileMatches = true
		var plan struct {
			Version string        `json:"version"`
			Zones   []string      `json:"zones"`
			Full    *fullPlanInfo `json:"full_catalog"`
		}
		if err := json.Unmarshal(raw, &plan); err != nil {
			return out, err
		}
		zones, err := checkedZones(plan.Zones)
		if err != nil || plan.Version == "" || !slices.Equal(zones, out.CommittedZones) {
			return out, fmt.Errorf("plan's expected zones differ from committed native states: %v", err)
		}
		out.PlanVersion = plan.Version
		if plan.Full != nil {
			f := plan.Full
			layerZones, err := checkedZones(f.LayerZones)
			if err != nil || !slices.Equal(layerZones, layout.Zones) || len(layerZones) != 62 || !validSHA(f.CatalogSHA) || !validSHA(f.DownloadsSHA) || f.Tiles <= 0 || f.SourceBytes == 0 || f.CatalogBytes == 0 || f.DownloadsBytes == 0 || f.ChunkCells != layout.ChunkCells {
				return out, fmt.Errorf("invalid full catalog provenance in locked plan: %v", err)
			}
			// The plan's group order is retained only after validating unique
			// canonical zone names and all expected levels. It is a candidate
			// inventory, so observed stored chunks may be fewer.
			var candidateNames, populatedNames []string
			levelNames := layout.Levels
			for _, z := range f.Candidates {
				candidateNames = append(candidateNames, z.Zone)
				if z.Levels[layout.Native] != 0 {
					populatedNames = append(populatedNames, z.Zone)
				}
				if len(z.Levels) != len(levelNames) {
					return out, fmt.Errorf("invalid plan candidate levels in zone %s", z.Zone)
				}
				for _, name := range levelNames {
					if count, ok := z.Levels[name]; !ok || (z.Levels[layout.Native] == 0 && count != 0) {
						return out, fmt.Errorf("missing candidate level %s in zone %s", name, z.Zone)
					}
				}
			}
			names, err := checkedZones(candidateNames)
			if err != nil || !slices.Equal(names, layout.Zones) {
				return out, fmt.Errorf("full catalog candidate zones differ from layer layout: %v", err)
			}
			slices.Sort(populatedNames)
			if !slices.Equal(populatedNames, out.CommittedZones) {
				return out, fmt.Errorf("nonempty candidate zones differ from committed zones")
			}
			slices.SortFunc(f.Candidates, func(a, b candidateZone) int { return strings.Compare(a.Zone, b.Zone) })
			out.FullCatalog = f
		}
	}
	if layout.PlanSHA != "" && !out.PlanFileMatches {
		return out, fmt.Errorf("layer names a runner plan but its local marker is missing")
	}
	return out, nil
}

type commitEvidence struct {
	Zone     string `json:"zone,omitempty"`
	Snapshot string `json:"snapshot"`
	Message  string `json:"message"`
	Base     string `json:"overview_base,omitempty"`
	Since    string `json:"overview_since,omitempty"`
	Complete string `json:"overview_complete,omitempty"`
}

type historyReport struct {
	NativeIsAncestor bool             `json:"native_is_final_ancestor"`
	RunnerTagsMatch  bool             `json:"runner_tags_match"`
	IngestCommits    []commitEvidence `json:"ingest_commits"`
	PostNative       []commitEvidence `json:"post_native_commits"`
	OverviewComplete bool             `json:"full_overview_marker_verified"`
}

func verifyHistory(ctx context.Context, repo *icechunk.Repository, disk *inventory, native, final icechunk.SnapshotID,
	lock lockReport, nativeReport snapshotReport) (historyReport, error) {
	out := historyReport{IngestCommits: []commitEvidence{}, PostNative: []commitEvidence{}}
	seen := map[icechunk.SnapshotID]bool{}
	var ancestry []icechunk.SnapshotInfo
	nativeIndex := -1
	for info, err := range repo.Ancestry(ctx, icechunk.AtSnapshot(final)) {
		if err != nil {
			return out, err
		}
		if seen[info.ID] {
			return out, fmt.Errorf("cycle or duplicate snapshot in ancestry")
		}
		if len(ancestry) > 0 {
			previous := ancestry[len(ancestry)-1]
			if previous.ParentID == nil || *previous.ParentID != info.ID {
				return out, fmt.Errorf("snapshot ancestry parent mismatch")
			}
		}
		seen[info.ID] = true
		if _, err := disk.require("snapshots/" + info.ID.String()); err != nil {
			return out, err
		}
		if info.ID == native {
			nativeIndex = len(ancestry)
		}
		ancestry = append(ancestry, info)
	}
	if len(ancestry) == 0 || ancestry[len(ancestry)-1].ID != icechunk.InitialSnapshotID || ancestry[len(ancestry)-1].ParentID != nil {
		return out, fmt.Errorf("snapshot ancestry has no initial snapshot")
	}
	if nativeIndex < 0 {
		return out, fmt.Errorf("native snapshot is not an ancestor of final snapshot")
	}
	out.NativeIsAncestor = true
	if lock.PlanFileMatches {
		for _, item := range []struct {
			name string
			id   icechunk.SnapshotID
		}{{"ingest/" + lock.Source + "/" + lock.SHA256, native}, {"overview/" + lock.Source + "/" + lock.SHA256, final}} {
			id, err := repo.LookupTag(ctx, item.name)
			if err != nil || id != item.id {
				return out, fmt.Errorf("runner tag %s does not mark the requested snapshot: %v", item.name, err)
			}
		}
		out.RunnerTagsMatch = true
	}
	commits := map[string]commitEvidence{}
	var baseline string
	stateCounts := map[string]uint64{}
	for _, z := range nativeReport.Zones {
		if z.Ingest != nil {
			stateCounts[z.Zone] = z.Ingest.Chunks
		}
	}
	for _, info := range ancestry[nativeIndex:] {
		if info.Message == "create layer "+layerName && baseline == "" {
			baseline = info.ID.String()
		}
		if info.Metadata["utm:ingest"] != lock.Source || info.Metadata["utm:lock"] != lock.SHA256 {
			continue
		}
		prefix := fmt.Sprintf("ingest %s into %s, zone ", lock.Source, layerName)
		z, ok := strings.CutPrefix(info.Message, prefix)
		zone, countText, found := strings.Cut(z, ": ")
		count, countErr := strconv.ParseUint(strings.TrimSuffix(countText, " chunks"), 10, 64)
		if !ok || !found || !strings.HasSuffix(countText, " chunks") || countErr != nil || count != stateCounts[zone] || !slices.Contains(lock.CommittedZones, zone) || commits[zone].Snapshot != "" {
			return out, fmt.Errorf("unexpected or repeated source-lock zone commit %s", info.ID)
		}
		if field, ok := info.Metadata["utm:ingest_zone"]; ok && field != zone {
			return out, fmt.Errorf("native zone commit metadata differs from its message")
		}
		commits[zone] = commitEvidence{Zone: zone, Snapshot: info.ID.String(), Message: info.Message}
	}
	if !slices.Equal(slices.Sorted(maps.Keys(commits)), lock.CommittedZones) {
		return out, fmt.Errorf("native zone commit history does not match locked zone state")
	}
	for _, z := range lock.CommittedZones {
		out.IngestCommits = append(out.IngestCommits, commits[z])
	}
	if lock.PlanFileMatches {
		if len(ancestry[nativeIndex:]) != len(commits)+3 || ancestry[len(ancestry)-2].Message != "create grid" || ancestry[len(ancestry)-3].ID.String() != baseline {
			return out, fmt.Errorf("runner native history has unexpected initialization or unrelated commits")
		}
	}
	var overviewZones []string
	for i := nativeIndex - 1; i >= 0; i-- {
		info := ancestry[i]
		e := commitEvidence{Snapshot: info.ID.String(), Message: info.Message}
		e.Zone, _ = info.Metadata["utm:overviews_zone"].(string)
		e.Base, _ = info.Metadata["utm:overviews_base"].(string)
		e.Since, _ = info.Metadata["utm:overviews_since"].(string)
		e.Complete, _ = info.Metadata["utm:overviews_complete"].(string)
		if lock.FullCatalog != nil {
			if info.Metadata["utm:overviews_of"] != layerName || e.Base != native.String() || baseline == "" || e.Since != baseline {
				return out, fmt.Errorf("unexpected full overview checkpoint %s", info.ID)
			}
			if i == 0 {
				if e.Complete != lock.SHA256 || e.Zone != "" || info.Message != "complete overviews of "+layerName {
					return out, fmt.Errorf("missing full overview completion marker at final snapshot")
				}
				out.OverviewComplete = true
			} else {
				if e.Complete != "" || !slices.Contains(lock.CommittedZones, e.Zone) || slices.Contains(overviewZones, e.Zone) {
					return out, fmt.Errorf("unexpected or repeated full overview zone commit %s", info.ID)
				}
				overviewZones = append(overviewZones, e.Zone)
			}
		}
		out.PostNative = append(out.PostNative, e)
	}
	if lock.FullCatalog != nil {
		slices.Sort(overviewZones)
		if !out.OverviewComplete || !slices.Equal(overviewZones, lock.CommittedZones) {
			return out, fmt.Errorf("full overview history lacks the expected zone checkpoints and final marker")
		}
	}
	return out, nil
}
