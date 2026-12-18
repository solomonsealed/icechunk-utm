package main

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source/glo30"
	"github.com/solomonsealed/icechunk-utm/space"
)

const (
	catalogPlanVersion = "glo30-catalog-sample-v1"
	maxCatalogBytes    = 16 << 20
	identityPolicy     = "finite HTTPS range GET with locked catalog ETag and object size; no redirects"
	catalogValidity    = "native mixed-band bilinear; nodata and NaN invalid; retain only cell centres within sample box"
)

type remoteLimits struct {
	Requests      int           `json:"requests"`
	ReservedBytes int64         `json:"reserved_bytes"`
	Concurrency   int           `json:"concurrent_requests"`
	Tiles         int           `json:"tiles_per_window"`
	CacheTiles    int           `json:"cache_tiles"`
	RequestTime   time.Duration `json:"request_timeout_ns"`
}

func (l remoteLimits) validate() error {
	if l.Requests <= 0 || l.ReservedBytes <= 0 || l.Concurrency <= 0 || l.Tiles <= 0 || l.CacheTiles <= 0 || l.RequestTime <= 0 {
		return fmt.Errorf("every remote request, byte, concurrency, tile, cache and request timeout cap must be positive")
	}
	return nil
}

type catalogPlan struct {
	SHA256             string       `json:"sha256"`
	CatalogBytes       int64        `json:"catalog_bytes"`
	CatalogTiles       int          `json:"catalog_tiles"`
	CatalogObjectBytes uint64       `json:"catalog_object_bytes"`
	Endpoint           string       `json:"endpoint"`
	Identity           string       `json:"identity_policy"`
	Box                space.Box    `json:"sample_box"`
	ChunkCells         uint64       `json:"chunk_cells"`
	Remote             remoteLimits `json:"remote_limits"`
}

func validSample(b space.Box) bool {
	for _, x := range []float64{b.West, b.South, b.East, b.North} {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return false
		}
	}
	span := b.East - b.West
	if span < 0 {
		span += 360
	}
	return b.West >= -180 && b.West <= 180 && b.East >= -180 && b.East <= 180 &&
		b.South >= -90 && b.North <= 90 && b.North > b.South && b.North-b.South <= 1 && span > 0 && span <= 1
}

func parseSample(text string) (space.Box, error) {
	parts := strings.Split(text, ",")
	if len(parts) != 4 {
		return space.Box{}, fmt.Errorf("sample needs west,south,east,north")
	}
	var v [4]float64
	for i, part := range parts {
		n, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return space.Box{}, err
		}
		v[i] = n
	}
	b := space.Box{West: v[0], South: v[1], East: v[2], North: v[3]}
	if !validSample(b) {
		return b, fmt.Errorf("sample must be a nonempty geographic box at most one degree on each axis")
	}
	return b, nil
}

func buildCatalogPlan(ctx context.Context, src utmdb.Source, c catalogPlan, caps limits) (*ingestPlan, error) {
	if err := c.Remote.validate(); err != nil {
		return nil, err
	}
	if !validSample(c.Box) || !validDigest(c.SHA256) || c.Identity != identityPolicy || c.CatalogBytes <= 0 || c.CatalogBytes > caps.InputBytes || c.CatalogTiles <= 0 || c.CatalogObjectBytes == 0 {
		return nil, fmt.Errorf("invalid locked catalog sample")
	}
	p := ingestPlan{Version: catalogPlanVersion, Catalog: &c, Limits: caps, InputBytes: c.CatalogBytes, Validity: catalogValidity}
	return planCoverage(ctx, src, p)
}

// scopedCatalog keeps the full router, including all halo tiles. It clips
// candidate coverage for a small geographic sample and masks sampled
// destination cell centres only after the real mixed-band sampler runs.
type scopedCatalog struct {
	*glo30.Router
	box space.Box
}

func (s *scopedCatalog) Bounds(ctx context.Context) (space.Box, error) { return s.box, ctx.Err() }

func boxParts(b space.Box) []space.Box {
	if b.West <= b.East {
		return []space.Box{b}
	}
	return []space.Box{{West: b.West, South: b.South, East: 180, North: b.North}, {West: -180, South: b.South, East: b.East, North: b.North}}
}

func clipCoverage(boxes []space.Box, clip space.Box) []space.Box {
	var out []space.Box
	for _, b := range boxes {
		for _, a := range boxParts(b) {
			for _, c := range boxParts(clip) {
				i := space.Box{West: max(a.West, c.West), South: max(a.South, c.South), East: min(a.East, c.East), North: min(a.North, c.North)}
				if i.West < i.East && i.South < i.North {
					out = append(out, i)
				}
			}
		}
	}
	return out
}

func (s *scopedCatalog) CoverageAt(ctx context.Context, level space.Level) ([]space.Box, error) {
	boxes, err := s.Router.CoverageAt(ctx, level)
	if err != nil {
		return nil, err
	}
	return clipCoverage(boxes, s.box), nil
}

func insideSample(b space.Box, lon, lat float64) bool {
	if !(lat >= b.South && lat <= b.North) {
		return false
	}
	if lon < -180 || lon > 180 {
		lon = space.WrapLon(lon)
	}
	if lon == 180 && b.West == -180 {
		lon = -180
	} else if lon == -180 && b.East == 180 {
		lon = 180
	}
	if b.West <= b.East {
		return lon >= b.West && lon <= b.East
	}
	return lon >= b.West || lon <= b.East
}

func (s *scopedCatalog) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	if err := s.Router.Fill(ctx, w, dst, valid); err != nil {
		return err
	}
	return maskSample(ctx, w, s.box, valid)
}

// The router may use an approximate mesh for interpolation within its
// established spatial tolerance, but the boundary of an approved sample is
// exact. Invert each populated destination centre before accepting it.
func maskSample(ctx context.Context, w space.Window, box space.Box, valid []bool) error {
	g := w.Grid()
	for y := range int(w.Rows) {
		if err := ctx.Err(); err != nil {
			return err
		}
		for x := range int(w.Cols) {
			i := y*int(w.Cols) + x
			if !valid[i] {
				continue
			}
			px, py := g.Centre(y, x)
			lon, lat, err := g.CRS.Inverse(px, py)
			if err != nil || !insideSample(box, lon, lat) {
				valid[i] = false
			}
		}
	}
	return nil
}

var _ utmdb.Source = (*scopedCatalog)(nil)

// newCatalogSource reads the exact locked inventory and constructs the
// router without fetching a COG. The returned catalog plan describes the
// actual verified bytes and source identity. CLI execution requires the
// public endpoint; tests pass a trusted local TLS fixture transport here.
func newCatalogSource(ctx context.Context, path string, c catalogPlan, caps limits, base http.RoundTripper) (*scopedCatalog, catalogPlan, *rangeBudget, error) {
	if base == nil {
		return nil, c, nil, fmt.Errorf("catalog requires an HTTP transport")
	}
	if err := caps.validate(); err != nil {
		return nil, c, nil, err
	}
	if err := c.Remote.validate(); err != nil {
		return nil, c, nil, err
	}
	if !validSample(c.Box) || (c.ChunkCells != 250 && c.ChunkCells != 500 && c.ChunkCells != 1000) {
		return nil, c, nil, fmt.Errorf("invalid sample box or chunk layout")
	}
	data, err := readLocked(path, c.SHA256, min(caps.InputBytes, int64(maxCatalogBytes)))
	if err != nil {
		return nil, c, nil, err
	}
	catalog, err := glo30.ReadCatalog(bytes.NewReader(data), c.SHA256)
	if err != nil {
		return nil, c, nil, err
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, c, nil, fmt.Errorf("expected a locked HTTPS object endpoint")
	}
	c.CatalogBytes, c.CatalogTiles, c.CatalogObjectBytes = int64(len(data)), catalog.Len(), catalog.SourceBytes()
	c.Identity = identityPolicy
	budget := &rangeBudget{base: base, endpoint: u, limits: c.Remote}
	router, err := glo30.NewRouter(ctx, catalog, &glo30.Options{Endpoint: c.Endpoint, Client: &http.Client{Transport: budget, Timeout: c.Remote.RequestTime}, MaxTilesPerWindow: c.Remote.Tiles, MaxWindows: 1, CacheTiles: c.Remote.CacheTiles, MaxRequests: c.Remote.Concurrency})
	if err != nil {
		return nil, c, nil, err
	}
	return &scopedCatalog{Router: router, box: c.Box}, c, budget, nil
}

// preflightCatalog opens the required locked COG metadata for every planned
// chunk before claiming the local repository. Full-resolution reads in the
// subsequent ingest are still pinned independently by the router.
func preflightCatalog(ctx context.Context, s *scopedCatalog, p *ingestPlan) error {
	for _, win := range p.Windows {
		for w := range win.Chunks(p.chunkCells()) {
			if err := s.WithWindow(ctx, w, func(_ []glo30.TileRaster) error { return nil }); err != nil {
				return fmt.Errorf("catalog preflight zone %s row %d col %d: %w", w.Zone, w.Row, w.Col, err)
			}
		}
	}
	return nil
}

// runCatalog validates the catalog identity and exact plan geometry before
// any remote reads, then preflights the selected objects before local writes.
// Report the accumulated budget even when the run fails during preflight.
func runCatalog(ctx context.Context, repo, path string, p *ingestPlan, lock []byte, base http.RoundTripper) (res *runResult, err error) {
	src, actual, budget, err := newCatalogSource(ctx, path, *p.Catalog, p.Limits, base)
	if err != nil {
		return nil, err
	}
	defer func() {
		if res == nil {
			res = &runResult{PlanSHA256: digest(lock)}
		}
		u := budget.totals()
		res.Remote = &u
	}()
	want, err := buildCatalogPlan(ctx, src, actual, p.Limits)
	if err != nil {
		return nil, err
	}
	if err := exactPlan(p, want); err != nil {
		return nil, err
	}
	if err := preflightCatalog(ctx, src, p); err != nil {
		return nil, err
	}
	return executeLocal(ctx, repo, p, lock, src)
}
