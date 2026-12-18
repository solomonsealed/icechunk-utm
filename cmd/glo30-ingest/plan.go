package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

const (
	planVersion = "glo30-local-ingest-v1"
	layerName   = "dem"
	sourceName  = "copernicus-glo30"
	planFile    = ".glo30-plan.json"
	maxManifest = 1 << 20
	maxPlan     = 64 << 20
)

// localManifest is the same locked inventory as the aligned COG mosaic
// rehearsal. Its original byte hash is retained with the inventory.
type localManifest struct {
	Version    string             `json:"version"`
	Tiles      []source.LockedCOG `json:"tiles"`
	Native     string             `json:"native"`
	ChunkCells uint64             `json:"chunk_cells"`
	Vertical   string             `json:"vertical"`
	Kernel     string             `json:"kernel"`
}

type limits struct {
	InputBytes  int64         `json:"input_bytes"`
	Chunks      int           `json:"candidate_chunks"`
	OutputBytes int64         `json:"repository_bytes"`
	Objects     int           `json:"repository_objects"`
	Timeout     time.Duration `json:"timeout_ns"`
}

func (l limits) validate() error {
	if l.InputBytes <= 0 || l.Chunks <= 0 || l.OutputBytes <= 0 || l.Objects <= 0 || l.Timeout <= 0 {
		return fmt.Errorf("every input, candidate chunk, repository byte, object and time cap must be positive")
	}
	return nil
}

// zoneIDs keeps the grid's path names visible in JSON instead of encoding
// []space.Zone (whose element type is uint8) as base64.
type zoneIDs []space.Zone

func (z zoneIDs) MarshalJSON() ([]byte, error) {
	ids := make([]string, len(z))
	for i, zone := range z {
		ids[i] = zone.String()
	}
	return json.Marshal(ids)
}

func (z *zoneIDs) UnmarshalJSON(data []byte) error {
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		return err
	}
	out := make(zoneIDs, len(ids))
	for i, id := range ids {
		zone, err := space.ParseZone(id)
		if err != nil || zone.String() != id {
			return fmt.Errorf("invalid zone identifier %q", id)
		}
		out[i] = zone
	}
	*z = out
	return nil
}

type ingestPlan struct {
	Version        string         `json:"version"`
	ManifestSHA256 string         `json:"manifest_sha256,omitempty"`
	Manifest       *localManifest `json:"manifest,omitempty"`
	Catalog        *catalogPlan   `json:"catalog,omitempty"`
	Full           *fullPlan      `json:"full_catalog,omitempty"`
	Limits         limits         `json:"limits"`
	Layer          string         `json:"layer"`
	DataType       string         `json:"data_type"`
	Units          string         `json:"units"`
	Fill           string         `json:"fill"`
	Validity       string         `json:"validity"`
	Aggregate      string         `json:"aggregate"`
	Compressor     string         `json:"compressor"`
	Frame          space.Frame    `json:"source_frame"`
	GridVersion    int            `json:"grid_version"`
	GridFrame      string         `json:"grid_frame"`
	GridEpoch      float64        `json:"grid_epoch"`
	OverlapM       float64        `json:"overlap_m"`
	Overviews      []string       `json:"overviews"`
	Zones          zoneIDs        `json:"zones"`
	Windows        []space.Window `json:"native_windows"`
	NativeChunks   int            `json:"native_chunks"`
	OverviewBound  int            `json:"overview_chunks_upper_bound"`
	InputBytes     int64          `json:"locked_input_bytes"`
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func validDigest(hash string) bool {
	b, err := hex.DecodeString(hash)
	return err == nil && len(b) == sha256.Size && hash == hex.EncodeToString(b)
}

func readFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, fmt.Errorf("%s must be a regular file of at most %d bytes", path, limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return data, err
}

func decodeJSON(data []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("expected exactly one JSON value")
	}
	return nil
}

func readLocked(path, hash string, limit int64) ([]byte, error) {
	if !validDigest(hash) {
		return nil, fmt.Errorf("expected a lowercase SHA-256 digest")
	}
	b, err := readFile(path, limit)
	if err != nil {
		return nil, err
	}
	if got := digest(b); got != hash {
		return nil, fmt.Errorf("%s SHA-256 %s, want %s", path, got, hash)
	}
	return b, nil
}

func openSource(ctx context.Context, dir string, m localManifest, caps limits) (*source.COGMosaic, error) {
	if err := caps.validate(); err != nil {
		return nil, err
	}
	if m.Version != "local-cog-mosaic-v1" || m.Native != "25m" || m.Vertical != "EGM2008" || m.Kernel != "bilinear" ||
		(m.ChunkCells != 250 && m.ChunkCells != 500 && m.ChunkCells != 1000) {
		return nil, fmt.Errorf("unsupported GLO-30 manifest version, layout, kernel or vertical datum")
	}
	return source.OpenLocalCOGMosaic(ctx, dir, m.Tiles, caps.InputBytes)
}

func buildPlan(ctx context.Context, src utmdb.Source, m localManifest, manifestHash string, caps limits) (*ingestPlan, error) {
	if !validDigest(manifestHash) {
		return nil, fmt.Errorf("source must have a locked manifest")
	}
	p := ingestPlan{
		Version: planVersion, ManifestSHA256: manifestHash, Manifest: &m, Limits: caps,
		Validity: "numeric nodata and NaN are invalid; shared valid posts agree",
	}
	for _, asset := range m.Tiles {
		if asset.Size <= 0 || asset.Size > caps.InputBytes-p.InputBytes {
			return nil, fmt.Errorf("locked assets exceed input-byte cap")
		}
		p.InputBytes += asset.Size
	}
	return planCoverage(ctx, src, p)
}

func (p *ingestPlan) chunkCells() uint64 {
	if p.Full != nil {
		return p.Full.ChunkCells
	}
	if p.Catalog != nil {
		return p.Catalog.ChunkCells
	}
	return p.Manifest.ChunkCells
}

// planCoverage uses the same planner as DB.Ingest. The source is already
// verified and in the layer's frame. Each native candidate can dirty at
// most one chunk per overview level, which bounds the additional work.
func planCoverage(ctx context.Context, src utmdb.Source, p ingestPlan) (*ingestPlan, error) {
	if err := p.Limits.validate(); err != nil {
		return nil, err
	}
	if src.Frame() != (space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}) {
		return nil, fmt.Errorf("source must use the WGS 84 / EGM2008 frame")
	}
	windows, count, err := utmdb.SourceWindows(ctx, src, space.M25, p.chunkCells())
	if err != nil {
		return nil, err
	}
	levels := space.M25.Overviews()
	if count <= 0 || count > p.Limits.Chunks {
		return nil, fmt.Errorf("candidate work exceeds cap of %d chunks (native %d), or has no coverage", p.Limits.Chunks, count)
	}
	if p.Full == nil && count > p.Limits.Chunks/(1+len(levels)) {
		return nil, fmt.Errorf("candidate work exceeds cap of %d native and overview chunks (native %d, %d overview levels)", p.Limits.Chunks, count, len(levels))
	}
	p.Layer, p.DataType, p.Units, p.Fill, p.Aggregate = layerName, "float32", "m", "NaN", "mean"
	p.Compressor, p.Frame, p.GridVersion = "blosc/zstd/5/shuffle", src.Frame(), space.GridVersion
	p.GridFrame, p.GridEpoch, p.OverlapM = space.FrameName, space.Epoch, space.OverlapM
	p.Windows, p.NativeChunks, p.OverviewBound = windows, count, count*len(levels)
	for _, level := range levels {
		p.Overviews = append(p.Overviews, level.String())
	}
	for _, z := range space.Zones() {
		if slices.ContainsFunc(windows, func(w space.Window) bool { return w.Zone == z }) {
			p.Zones = append(p.Zones, z)
		}
	}
	if p.Full != nil {
		counts, overview, err := fullCandidates(ctx, windows, p.chunkCells(), p.Limits.Chunks-count)
		if err != nil {
			return nil, err
		}
		p.Full.Candidates = counts
		p.OverviewBound = overview
	}
	return &p, nil
}

func (p *ingestPlan) layerZones() []space.Zone {
	if p.Full != nil {
		return space.Zones()
	}
	return p.Zones
}

func replan(ctx context.Context, src utmdb.Source, p *ingestPlan) (*ingestPlan, error) {
	switch {
	case p.Version == planVersion && p.Manifest != nil && p.Catalog == nil && p.Full == nil:
		return buildPlan(ctx, src, *p.Manifest, p.ManifestSHA256, p.Limits)
	case p.Version == catalogPlanVersion && p.Catalog != nil && p.Manifest == nil && p.Full == nil:
		return buildCatalogPlan(ctx, src, *p.Catalog, p.Limits)
	case p.Version == fullPlanVersion && p.Full != nil && p.Manifest == nil && p.Catalog == nil:
		return buildFullPlan(ctx, src, *p.Full, p.Limits)
	default:
		return nil, fmt.Errorf("unsupported ingest plan source")
	}
}

// exactPlan compares the approved settings with a fresh source-derived plan.
func exactPlan(approved, actual *ingestPlan) error {
	a, err := json.Marshal(approved)
	if err != nil {
		return err
	}
	b, err := json.Marshal(actual)
	if err != nil {
		return err
	}
	if !bytes.Equal(a, b) {
		return fmt.Errorf("locked ingest plan differs from the verified source or current layout")
	}
	return nil
}
