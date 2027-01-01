package copcsrc

import (
	"context"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/icechunk-utm/internal/cache"
)

// DefaultCacheBytes is what the cache of a source holds unless Options.Cache
// gives another.
const DefaultCacheBytes = 64 << 20

// A Cache keeps decoded nodes from one window to the next. The nodes near an
// octree's root reach every window, and most leaves reach several. Sources can
// share a cache, which pays for several sources of one copc.File, such as a DEM
// and its counts. It is safe for concurrent use, and windows that need a node at
// the same time share its load.
type Cache struct {
	nodes *cache.Cache[nodeID, node]
}

type nodeID struct {
	f   *copc.File
	key copc.Key
}

type node struct {
	points *las.Points
	fields las.Field // that it was read for
}

// NewCache returns a cache that holds up to maxBytes of decoded points.
func NewCache(maxBytes int64) *Cache {
	return &Cache{cache.New[nodeID](maxBytes, func(n node) int64 { return pointBytes(n.points) })}
}

// read returns the points of a node with at least the given columns. The caller
// must not change them.
func (c *Cache) read(ctx context.Context, f *copc.File, e copc.Entry, fields las.Field) (*las.Points, error) {
	id := nodeID{f, e.Key}
	for {
		n, loading, ok := c.nodes.Claim(id)
		switch {
		case ok && n.fields&fields == fields:
			return n.points, nil
		case ok:
			// Another source of the file needs other columns. Read those of both.
			fields |= n.fields
			c.nodes.Drop(id)
		case loading == nil:
			p, err := f.ReadNode(ctx, e, fields)
			c.nodes.Finish(id, node{p, fields}, err == nil)
			return p, err
		default:
			// The window that loads it may fail or give up, so look again after that.
			select {
			case <-loading:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
}

// pointBytes is the size of the columns that a node was read with.
func pointBytes(p *las.Points) int64 {
	n := len(p.ReturnNumber) + len(p.NumberOfReturns) + len(p.Flags) + len(p.Classification) + len(p.UserData) +
		len(p.ScannerChannel) + len(p.WavePacketIndex) + len(p.Extra)
	n += 2 * (len(p.Intensity) + len(p.ScanAngle) + len(p.PointSourceID) + len(p.Red) + len(p.Green) + len(p.Blue) + len(p.NIR))
	n += 4 * (len(p.X) + len(p.Y) + len(p.Z) + len(p.WaveSize) + len(p.WaveLocation) + len(p.WaveXT) + len(p.WaveYT) + len(p.WaveZT))
	n += 8 * (len(p.GPSTime) + len(p.WaveOffset))
	return int64(n)
}
