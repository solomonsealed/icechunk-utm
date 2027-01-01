package source

import (
	"container/list"
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/solomonsealed/zarr-go"
)

// A BlockCache keeps decoded chunks of rasters between fills. A window seldom
// ends where a raster's chunks do, so neighbouring windows need the same ones:
// without a cache, each fetches and decodes them again. Rasters can share one.
// It is safe for concurrent use, and callers that need a chunk at the same time
// share its load.
type BlockCache struct {
	mu     sync.Mutex
	max    int64
	used   int64
	lru    list.List // of *cachedBlock, the one used last first
	blocks map[blockID]*list.Element
	loads  map[blockID]chan struct{} // closed when the load ends
}

type blockID struct {
	raster   any // a *rasterID, or a string made of RasterOptions.CacheKey
	row, col int
}

// rasterID tells rasters apart by address. Copies of a Raster share it.
type rasterID struct{ _ byte }

type cachedBlock struct {
	id     blockID
	values *zarr.NDArray
}

// blockOverhead is about what the cache needs for a block besides its cells.
const blockOverhead = 256

func (b *cachedBlock) size() int64 { return int64(len(b.values.Data)) + blockOverhead }

// NewBlockCache returns a cache that holds up to maxBytes of decoded cells, in
// the type that the raster decodes to.
func NewBlockCache(maxBytes int64) *BlockCache {
	return &BlockCache{max: maxBytes, blocks: map[blockID]*list.Element{}, loads: map[blockID]chan struct{}{}}
}

// claim returns a block, or a channel that is closed once another caller's load
// of it has ended. If it returns neither, the caller has to load the block and
// call finish.
func (c *BlockCache) claim(id blockID) (values *zarr.NDArray, loading <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.blocks[id]; e != nil {
		c.lru.MoveToFront(e)
		return e.Value.(*cachedBlock).values, nil
	}
	if l := c.loads[id]; l != nil {
		return nil, l
	}
	c.loads[id] = make(chan struct{})
	return nil, nil
}

// finish ends a load. It keeps the block, or nothing if values is nil because
// the load failed.
func (c *BlockCache) finish(id blockID, values *zarr.NDArray) {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.loads[id])
	delete(c.loads, id)
	if values == nil {
		return
	}
	b := &cachedBlock{id, values}
	c.blocks[id] = c.lru.PushFront(b)
	for c.used += b.size(); c.used > c.max; {
		old := c.lru.Remove(c.lru.Back()).(*cachedBlock)
		delete(c.blocks, old.id)
		c.used -= old.size()
	}
}

// A region is a rectangle of a raster's cells.
type region struct{ row, col, rows, cols int }

// blocks are the chunks of a raster that a region touches.
type blocks struct {
	s              *Raster
	h, w           int // of a chunk that the raster's edge doesn't cut
	r0, c0, nr, nc int // the first chunk and their numbers
}

// blocksOf returns the chunks that r touches, and whether the cache can hold
// them all. If it can't, loading whole chunks would be in vain.
func (s *Raster) blocksOf(r region) (blocks, bool) {
	chunks := s.v.Array.Chunks()
	if chunks == nil || r.rows <= 0 || r.cols <= 0 { // nil if they differ in size
		return blocks{}, false
	}
	b := blocks{s: s, h: int(min(chunks[s.ry], uint64(s.grid.Rows))), w: int(min(chunks[s.rx], uint64(s.grid.Cols)))}
	b.r0, b.c0 = r.row/b.h, r.col/b.w
	b.nr, b.nc = (r.row+r.rows-1)/b.h-b.r0+1, (r.col+r.cols-1)/b.w-b.c0+1
	size := 8
	if dt, err := zarr.ParseDataType(s.v.DataType()); err == nil && dt.Size > 0 {
		size = dt.Size
	}
	return b, float64(b.nr*b.nc)*(float64(b.h*b.w)*float64(size)+blockOverhead) <= float64(s.opts.Cache.max)
}

func (b blocks) id(i int) blockID { return blockID{b.s.id, b.r0 + i/b.nc, b.c0 + i%b.nc} }

// region returns the cells of block i.
func (b blocks) region(i int) region {
	r := region{row: (b.r0 + i/b.nc) * b.h, col: (b.c0 + i%b.nc) * b.w}
	r.rows, r.cols = min(b.h, b.s.grid.Rows-r.row), min(b.w, b.s.grid.Cols-r.col)
	return r
}

// readCached assembles a region from blocks, and loads those that the cache
// lacks.
func (s *Raster) readCached(ctx context.Context, r region, b blocks) (*zarr.NDArray, error) {
	cache, got := s.opts.Cache, make([]*zarr.NDArray, b.nr*b.nc)
	for {
		var missing []int
		var other <-chan struct{}
		for i := range got {
			if got[i] != nil {
				continue
			}
			values, loading := cache.claim(b.id(i))
			switch {
			case values != nil:
				got[i] = values
			case loading != nil:
				other = loading
			default:
				missing = append(missing, i)
			}
		}
		if len(missing) > 0 {
			err := b.load(ctx, got, missing)
			for _, i := range missing {
				cache.finish(b.id(i), got[i])
			}
			if err != nil {
				return nil, err
			}
		}
		if other == nil {
			break
		}
		// The caller that loads it may fail or give up, so look again after that.
		select {
		case <-other:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	// A copy even of a whole block, so that nobody can change what is kept.
	return b.join(r, got), nil
}

// load reads the missing blocks and no others. It reads those that form a
// rectangle with one call, so that a store can join their requests.
func (b blocks) load(ctx context.Context, got []*zarr.NDArray, missing []int) error {
	lacks := make([]bool, len(got))
	for _, i := range missing {
		lacks[i] = true
	}
	for _, i := range missing {
		if !lacks[i] {
			continue // part of an earlier rectangle
		}
		nr, nc := 1, 1
		for i%b.nc+nc < b.nc && lacks[i+nc] {
			nc++
		}
		for i+nr*b.nc < len(lacks) && !slices.Contains(lacks[i+nr*b.nc:i+nr*b.nc+nc], false) {
			nr++
		}
		first, last := b.region(i), b.region(i+(nr-1)*b.nc+nc-1)
		all := region{first.row, first.col, last.row + last.rows - first.row, last.col + last.cols - first.col}
		values, err := b.s.readRegion(ctx, all)
		if err != nil {
			return err
		}
		if size := values.DataType.Size; size <= 0 || len(values.Data) != all.rows*all.cols*size {
			return fmt.Errorf("source: variable %q doesn't decode to numbers", b.s.v.Name)
		}
		for k := range nr * nc {
			j := i + k/nc*b.nc + k%nc
			lacks[j] = false
			if nr*nc == 1 {
				got[j] = values
				break
			}
			r := b.region(j)
			got[j] = newCells(r, values.DataType)
			copyCells(got[j], r, values, all)
		}
	}
	return nil
}

func (b blocks) join(r region, got []*zarr.NDArray) *zarr.NDArray {
	out := newCells(r, got[0].DataType)
	for i, values := range got {
		copyCells(out, r, values, b.region(i))
	}
	return out
}

func newCells(r region, dt zarr.DataType) *zarr.NDArray {
	return &zarr.NDArray{Shape: []uint64{uint64(r.rows), uint64(r.cols)}, DataType: dt, Data: make([]byte, r.rows*r.cols*dt.Size)}
}

// copyCells copies the cells that two regions share, from src with the cells of
// s to dst with those of d.
func copyCells(dst *zarr.NDArray, d region, src *zarr.NDArray, s region) {
	size := dst.DataType.Size
	left, right := max(d.col, s.col), min(d.col+d.cols, s.col+s.cols)
	for row := max(d.row, s.row); row < min(d.row+d.rows, s.row+s.rows); row++ {
		to, from := (row-d.row)*d.cols-d.col, (row-s.row)*s.cols-s.col
		copy(dst.Data[(to+left)*size:(to+right)*size], src.Data[(from+left)*size:])
	}
}
