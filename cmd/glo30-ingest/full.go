package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source/glo30"
	"github.com/solomonsealed/icechunk-utm/space"
)

const fullPlanVersion = "glo30-downloaded-catalog-v1"
const fullValidity = "native mixed-band bilinear; numeric nodata and NaN invalid; complete catalog coverage with source halo"

type localLimits struct {
	VerifyBytes      uint64 `json:"verify_bytes"`
	RangeReads       uint64 `json:"range_reads"`
	RangeBytes       uint64 `json:"range_bytes"`
	OpenFiles        int    `json:"open_files"`
	Tiles            int    `json:"tiles_per_window"`
	CacheTiles       int    `json:"cache_tiles"`
	ZoneConcurrency  int    `json:"zone_concurrency"`
	ChunkConcurrency int    `json:"chunk_concurrency"`
}

func (l localLimits) validate() error {
	if l.VerifyBytes == 0 || l.RangeReads == 0 || l.RangeBytes == 0 || l.OpenFiles <= 0 || l.Tiles <= 0 || l.CacheTiles <= 0 ||
		l.ZoneConcurrency <= 0 || l.ChunkConcurrency <= 0 || l.ZoneConcurrency > len(space.Zones()) || l.ZoneConcurrency > math.MaxInt/l.ChunkConcurrency {
		return fmt.Errorf("every local read, file, tile, and concurrency cap must be positive and representable")
	}
	return nil
}

type zoneCandidates struct {
	Zone   string         `json:"zone"`
	Levels map[string]int `json:"levels"`
}

type fullPlan struct {
	CatalogSHA256   string           `json:"catalog_sha256"`
	DownloadsSHA256 string           `json:"downloads_sha256"`
	CatalogBytes    int64            `json:"catalog_bytes"`
	DownloadsBytes  int64            `json:"downloads_bytes"`
	Tiles           int              `json:"tiles"`
	SourceBytes     uint64           `json:"source_bytes"`
	TilesRoot       string           `json:"tiles_root"`
	Repository      string           `json:"repository"`
	Identity        string           `json:"identity_policy"`
	ChunkCells      uint64           `json:"chunk_cells"`
	LayerZones      zoneIDs          `json:"layer_zones"`
	Candidates      []zoneCandidates `json:"candidates_by_zone"`
	Local           localLimits      `json:"local_limits"`
}

const localIdentity = "exact sorted catalog and downloaded-file manifest; confined local files; full SHA-256 before first use"

// The two manifests are finite metadata. Their complete hashes and the
// canonical local asset directory are locked; all file paths and sizes are
// checked once before execution. The router verifies each needed file's
// full SHA-256 on first use and checks its identity during range reads.
func newFullSource(ctx context.Context, catalogPath, downloadsPath, tilesRoot, repo string, f fullPlan, caps limits) (*glo30.LocalRouter, fullPlan, error) {
	if err := caps.validate(); err != nil {
		return nil, f, err
	}
	if err := f.Local.validate(); err != nil {
		return nil, f, err
	}
	if f.ChunkCells != 250 && f.ChunkCells != 500 && f.ChunkCells != 1000 {
		return nil, f, fmt.Errorf("unsupported native chunk side")
	}
	root, err := filepath.Abs(tilesRoot)
	if err != nil {
		return nil, f, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, f, err
	}
	repo, err = canonicalOutput(repo)
	if err != nil {
		return nil, f, err
	}
	if err := disjointOutput(root, repo); err != nil {
		return nil, f, err
	}
	catData, err := readLocked(catalogPath, f.CatalogSHA256, min(caps.InputBytes, int64(maxPlan)))
	if err != nil {
		return nil, f, err
	}
	remaining := caps.InputBytes - int64(len(catData))
	if remaining <= 0 {
		return nil, f, fmt.Errorf("catalog and downloads manifest exceed metadata byte cap")
	}
	downloadData, err := readLocked(downloadsPath, f.DownloadsSHA256, min(remaining, int64(maxPlan)))
	if err != nil {
		return nil, f, err
	}
	catalog, err := glo30.ReadCatalog(bytes.NewReader(catData), f.CatalogSHA256)
	if err != nil {
		return nil, f, err
	}
	downloads, err := glo30.ReadDownloads(bytes.NewReader(downloadData), f.DownloadsSHA256, catalog)
	if err != nil {
		return nil, f, err
	}
	f.CatalogBytes, f.DownloadsBytes = int64(len(catData)), int64(len(downloadData))
	f.Tiles, f.SourceBytes = downloads.Len(), downloads.SourceBytes()
	f.TilesRoot, f.Repository, f.Identity = root, repo, localIdentity
	if f.SourceBytes > f.Local.VerifyBytes {
		return nil, f, fmt.Errorf("verification budget cannot cover the complete downloaded source")
	}
	r, err := glo30.NewLocalRouter(ctx, catalog, downloads, root, &glo30.LocalOptions{
		MaxTilesPerWindow: f.Local.Tiles, MaxWindows: f.Local.ZoneConcurrency * f.Local.ChunkConcurrency,
		CacheTiles: f.Local.CacheTiles, MaxOpenFiles: f.Local.OpenFiles, MaxVerifyBytes: f.Local.VerifyBytes,
		MaxRangeReads: f.Local.RangeReads, MaxRangeBytes: f.Local.RangeBytes,
	})
	if err != nil {
		return nil, f, err
	}
	return r, f, nil
}

func buildFullPlan(ctx context.Context, src utmdb.Source, f fullPlan, caps limits) (*ingestPlan, error) {
	if err := f.Local.validate(); err != nil {
		return nil, err
	}
	if !validDigest(f.CatalogSHA256) || !validDigest(f.DownloadsSHA256) || f.CatalogBytes <= 0 || f.DownloadsBytes <= 0 ||
		f.CatalogBytes > caps.InputBytes-f.DownloadsBytes || f.Tiles <= 0 || f.SourceBytes == 0 || f.SourceBytes > f.Local.VerifyBytes ||
		!filepath.IsAbs(f.TilesRoot) || !filepath.IsAbs(f.Repository) || f.Identity != localIdentity {
		return nil, fmt.Errorf("invalid locked downloaded catalog")
	}
	f.LayerZones = space.Zones()
	f.Candidates = nil // always recomputed from the actual sparse source
	p := ingestPlan{Version: fullPlanVersion, Full: &f, Limits: caps, InputBytes: f.CatalogBytes + f.DownloadsBytes, Validity: fullValidity}
	return planCoverage(ctx, src, p)
}

// A changed fine chunk can affect only its unique parent at each level.
// Count that union exactly instead of multiplying global native work by
// four. The result is an upper bound on the chunks actually written, since
// nodata and unchanged parent chunks may suppress writes.
func fullCandidates(ctx context.Context, windows []space.Window, size uint64, remaining int) ([]zoneCandidates, int, error) {
	type coord struct{ row, col uint64 }
	type levelZone struct {
		zone  space.Zone
		level space.Level
	}
	parents := map[levelZone]map[coord]bool{}
	native := map[space.Zone]int{}
	total := 0
	for _, window := range windows {
		for w := range window.Chunks(size) {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			native[w.Zone]++
			r, c := w.Row/size, w.Col/size
			for lv := space.M25; ; {
				parent, factor, ok := lv.Parent()
				if !ok {
					break
				}
				r, c = r/uint64(factor), c/uint64(factor)
				key := levelZone{w.Zone, parent}
				if parents[key] == nil {
					parents[key] = map[coord]bool{}
				}
				if !parents[key][coord{r, c}] {
					if total >= remaining {
						return nil, 0, fmt.Errorf("native and unique overview candidate cap exceeded")
					}
					parents[key][coord{r, c}] = true
					total++
				}
				lv = parent
			}
		}
	}
	var counts []zoneCandidates
	for _, z := range space.Zones() {
		levels := map[string]int{space.M25.String(): native[z]}
		for _, lv := range space.M25.Overviews() {
			levels[lv.String()] = len(parents[levelZone{z, lv}])
		}
		counts = append(counts, zoneCandidates{Zone: z.String(), Levels: levels})
	}
	return counts, total, nil
}

// The output directory cannot be inside the immutable source directory or
// contain it. All actual global writes are made only by the caller's runner.
func canonicalOutput(repo string) (string, error) {
	if repo == "" {
		return "", fmt.Errorf("explicit local repository directory required")
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	abs = filepath.Join(parent, filepath.Base(abs))
	if st, err := os.Lstat(abs); err == nil {
		if !st.IsDir() {
			return "", fmt.Errorf("repository must be a real directory")
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return abs, nil
}

func disjointOutput(tilesRoot, repo string) error {
	a, err := filepath.Rel(tilesRoot, repo)
	if err == nil && filepath.IsLocal(a) {
		return fmt.Errorf("repository may not be inside downloaded tiles")
	}
	b, err := filepath.Rel(repo, tilesRoot)
	if err == nil && filepath.IsLocal(b) {
		return fmt.Errorf("downloaded tiles may not be inside repository")
	}
	return nil
}

func runFull(ctx context.Context, repo, catalog, downloads, tiles string, p *ingestPlan, lock []byte, stderr io.Writer) (*runResult, error) {
	progress := newJobProgress(stderr, p)
	defer progress.close()
	progress.stage("manifest_preflight")
	r, actual, err := newFullSource(ctx, catalog, downloads, tiles, repo, *p.Full, p.Limits)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	check := *p
	check.Full = &actual
	if err := exactPlan(p, &check); err != nil {
		return nil, err
	}
	progress.setSource(r.Stats)
	progress.stage("file_preflight")
	if err := r.CheckFiles(ctx); err != nil {
		return nil, err
	}
	progress.stage("coverage_preflight")
	result, err := executePlan(ctx, actual.Repository, p, lock, r, progress)
	if result != nil {
		stats := r.Stats()
		result.LocalSource = &stats
	}
	return result, err
}
