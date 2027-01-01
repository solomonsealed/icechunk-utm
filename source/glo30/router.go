package glo30

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/source/coghttp"
	"github.com/solomonsealed/icechunk-utm/space"
)

// Options bounds the router's working set. Zero values take the defaults.
// These limits apply per Router, including when several zones fill chunks
// concurrently. Keep one router for the ingest job to share the limits.
type Options struct {
	// Endpoint is the HTTPS catalog object directory, by default PublicEndpoint.
	// Include a nondefault endpoint in the ingest lock.
	Endpoint string
	// Client supplies a transport and per-request timeout. A zero timeout
	// takes 30 seconds. Nil uses http.DefaultClient's transport and timeout.
	Client *http.Client
	// MaxTilesPerWindow caps the tile references in one sampling piece.
	// The default of 512 allows a polar chunk to intersect a whole ring of
	// up to 360 one-degree longitude tiles.
	MaxTilesPerWindow int
	// MaxWindows is the number of simultaneous window leases, default 2.
	MaxWindows int
	// CacheTiles is the maximum retained metadata-only raster entries, default
	// 32. Evicted entries in an active window remain valid until it returns.
	CacheTiles int
	// MaxRequests bounds all concurrent HTTP range reads, including their
	// response bodies, across tile opens and sampling. Default 8.
	MaxRequests int
	// BlockBytes is the memory for decoded tile blocks, which neighbouring
	// windows share. Default 256 MiB, and none if negative.
	BlockBytes int64
}

// blockCache returns the router's cache of decoded blocks, nil for none.
func blockCache(bytes int64) *source.BlockCache {
	if bytes < 0 {
		return nil
	}
	if bytes == 0 {
		bytes = 256 << 20
	}
	return source.NewBlockCache(bytes)
}

// TileRaster is one selected catalog object and its pinned raster, valid
// for the duration of a WithWindow callback.
type TileRaster struct {
	Tile
	Raster *source.Raster
}

// Router owns the sparse routing geometry, bounded metadata cache and
// request/window limits of a catalog. It loads no TIFF bytes until a window
// is leased. Tile metadata is shared across active windows where possible.
// Construct a new Router for a different catalog identity.
type Router struct {
	catalog   *Catalog
	geometry  geometry
	endpoint  *url.URL
	openTile  func(context.Context, Tile) (*source.Raster, error)
	checkTile func(context.Context, Tile) error
	windows   chan struct{}
	maxTiles  int
	cacheMax  int

	mu      sync.Mutex
	lru     list.List
	cache   map[int]*list.Element
	opening map[int]*tileOpen
}

type cachedTile struct {
	id     int
	raster *source.Raster
}

type tileOpen struct {
	done   chan struct{}
	raster *source.Raster
	err    error
	// abandoned is whether the open failed because its caller gave up, which
	// says nothing to the others that wait for it.
	abandoned bool
}

// NewRouter builds the 25 m window index from locked catalog metadata. All
// tile opens are deferred until WithWindow. This works with the same
// CoverageAt sparse patch planner as other utmdb sources.
func NewRouter(ctx context.Context, c *Catalog, opts *Options) (*Router, error) {
	if c == nil || len(c.tiles) == 0 {
		return nil, fmt.Errorf("glo30: a validated nonempty catalog is required")
	}
	var o Options
	if opts != nil {
		o = *opts
	}
	if o.MaxRequests < 0 {
		return nil, fmt.Errorf("glo30: resource limits must be positive or zero for defaults")
	}
	if o.MaxRequests == 0 {
		o.MaxRequests = 8
	}
	if o.Endpoint == "" {
		o.Endpoint = PublicEndpoint
	}
	u, err := url.Parse(o.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("glo30: expected an HTTPS object directory without credentials, query or fragment")
	}
	if o.Client == nil {
		o.Client = http.DefaultClient
	}
	transport := o.Client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	timeout := o.Client.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	client := &http.Client{
		Transport: &limitedTransport{base: transport, slots: make(chan struct{}, o.MaxRequests)},
		Timeout:   timeout,
	}
	blocks := blockCache(o.BlockBytes)
	r, err := newRouter(ctx, c, o.MaxTilesPerWindow, o.MaxWindows, o.CacheTiles, func(ctx context.Context, t Tile) (*source.Raster, error) {
		obj := coghttp.Object{URL: u.JoinPath(t.Key).String(), ETag: t.ETag, Size: t.Size}
		frame := copernicusFrame()
		return coghttp.Open(ctx, obj, client, &source.RasterOptions{Frame: &frame, Cache: blocks, CacheKey: t.Key})
	})
	if err != nil {
		return nil, err
	}
	r.endpoint = u
	return r, nil
}

// Both remote and local tile openers use the same routing index, metadata
// cache, window leases and per-piece sampling limits.
func newRouter(ctx context.Context, c *Catalog, maxTiles, maxWindows, cacheTiles int, open func(context.Context, Tile) (*source.Raster, error)) (*Router, error) {
	if c == nil || c.Len() == 0 {
		return nil, fmt.Errorf("glo30: a validated nonempty catalog is required")
	}
	if maxTiles < 0 || maxWindows < 0 || cacheTiles < 0 {
		return nil, fmt.Errorf("glo30: resource limits must be positive or zero for defaults")
	}
	if maxTiles == 0 {
		maxTiles = 512
	}
	if maxWindows == 0 {
		maxWindows = 2
	}
	if cacheTiles == 0 {
		cacheTiles = 32
	}
	g, err := indexCatalog(ctx, c)
	if err != nil {
		return nil, err
	}
	return &Router{
		catalog: c, geometry: g, openTile: open,
		windows: make(chan struct{}, maxWindows), maxTiles: maxTiles, cacheMax: cacheTiles,
		cache: make(map[int]*list.Element), opening: make(map[int]*tileOpen),
	}, nil
}

// Endpoint returns the remote router's HTTPS object directory for the
// ingest lock, or an empty string for a local-file router.
func (r *Router) Endpoint() string {
	if r.endpoint == nil {
		return ""
	}
	return r.endpoint.String()
}

// WithWindow leases the required tile rasters, ordered by catalog key, while
// visit may sample the window. Missing catalog entries lead to an empty or
// partial tile set; a failure to read a present locked object is an error.
// The caller must use rasters within the callback only, so the live working
// set is bounded by MaxWindows * MaxTilesPerWindow plus CacheTiles, and the
// decoded blocks that are kept by BlockBytes. Concurrent
// callers wait for a window slot, with context cancellation. They share the
// opening of a tile, and one that gives up doesn't fail the others. Failed
// opens are never cached. The callback is invoked even when no tile is present.
func (r *Router) WithWindow(ctx context.Context, w space.Window, visit func([]TileRaster) error) error {
	if visit == nil {
		return fmt.Errorf("glo30: a window visitor is required")
	}
	select {
	case r.windows <- struct{}{}:
		defer func() { <-r.windows }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ids, err := r.tileIDs(w)
	if err != nil {
		return err
	}
	tiles := make([]TileRaster, 0, len(ids))
	for _, id := range ids {
		v, err := r.get(ctx, id)
		if err != nil {
			return err
		}
		tiles = append(tiles, TileRaster{Tile: r.catalog.tiles[id], Raster: v})
	}
	if err := r.checkLease(ctx, tiles); err != nil {
		return err
	}
	if err := visit(tiles); err != nil {
		return err
	}
	return r.checkLease(ctx, tiles)
}

func (r *Router) checkLease(ctx context.Context, tiles []TileRaster) error {
	if r.checkTile != nil {
		for _, t := range tiles {
			if err := r.checkTile(ctx, t.Tile); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// get returns a tile's raster, from the cache or by opening the tile. Callers
// that need a tile at once share the open and its failure. Only if the caller
// that opens it gives up does another one open it again.
func (r *Router) get(ctx context.Context, id int) (*source.Raster, error) {
	for {
		v, abandoned, err := r.tryGet(ctx, id)
		if !abandoned {
			return v, err
		}
	}
}

// tryGet is get, but reports an open that it waited for and that was abandoned.
func (r *Router) tryGet(ctx context.Context, id int) (v *source.Raster, abandoned bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	r.mu.Lock()
	if e := r.cache[id]; e != nil {
		r.lru.MoveToFront(e)
		v := e.Value.(cachedTile).raster
		r.mu.Unlock()
		return v, false, nil
	}
	if pending := r.opening[id]; pending != nil {
		r.mu.Unlock()
		select {
		case <-pending.done:
			return pending.raster, pending.abandoned, pending.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	pending := &tileOpen{done: make(chan struct{})}
	r.opening[id] = pending
	r.mu.Unlock()

	v, err = r.open(ctx, r.catalog.tiles[id])
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.opening, id)
	pending.raster, pending.err = v, err
	// The error alone doesn't tell: the timeout of an http.Client is a
	// context.DeadlineExceeded too, and holds for the others as well.
	pending.abandoned = err != nil && (ended(ctx) || errors.Is(err, context.Canceled))
	if err == nil {
		r.cache[id] = r.lru.PushFront(cachedTile{id: id, raster: v})
		for r.lru.Len() > r.cacheMax {
			e := r.lru.Back()
			delete(r.cache, e.Value.(cachedTile).id)
			r.lru.Remove(e)
		}
	}
	close(pending.done)
	return v, false, err
}

// ended reports whether a context is over. Its deadline counts from the moment
// it passes: a connection that has the same one can fail just before ctx.Err
// changes.
func ended(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && !time.Now().Before(deadline)
}

func (r *Router) open(ctx context.Context, t Tile) (*source.Raster, error) {
	v, err := r.openTile(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("glo30: open locked tile %q: %w", t.Key, err)
	}
	if err := validateGrid(t, v.Grid()); err != nil {
		return nil, err
	}
	return v, nil
}

// Validate actual metadata before using the nominal footprint as an index.
// The provider documents north/west anchored posts with east and south
// duplicate posts trimmed. A grid that differs from that contract cannot be
// safely routed using these footprints.
func validateGrid(t Tile, g space.Grid) error {
	if g.CRS == nil || g.CRS.Code != "EPSG:4326" || g.Cols != t.columns() || g.Rows != 3600 ||
		g.Transform[1] != 0 || g.Transform[3] != 0 {
		return fmt.Errorf("glo30: tile %q has an unexpected CRS, rotation or dimensions", t.Key)
	}
	const tolerance = 1e-8 // degrees, much less than one source sample
	west, north := g.Centre(0, 0)
	if !(math.Abs(g.Transform[0]*float64(g.Cols)-1) <= tolerance &&
		math.Abs(g.Transform[4]*float64(g.Rows)+1) <= tolerance &&
		math.Abs(space.WrapLon(west-float64(t.Lon))) <= tolerance &&
		math.Abs(north-float64(t.Lat+1)) <= tolerance) {
		return fmt.Errorf("glo30: tile %q has an unexpected sample spacing or registration", t.Key)
	}
	return nil
}
