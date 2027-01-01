package source

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	geozarr "github.com/solomonsealed/geozarr-go"
	zarr "github.com/solomonsealed/zarr-go"
)

// chunkStore counts the reads of each chunk, and calls onChunk before one.
type chunkStore struct {
	*zarr.MemoryStore
	mu      sync.Mutex
	reads   map[string]int
	onChunk func(ctx context.Context, key string) error
}

func (s *chunkStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	if strings.HasPrefix(key, "elevation/c/") {
		s.mu.Lock()
		s.reads[key]++
		onChunk := s.onChunk
		s.mu.Unlock()
		if onChunk != nil {
			if err := onChunk(ctx, key); err != nil {
				return nil, false, err
			}
		}
	}
	return s.MemoryStore.Get(ctx, key, r)
}

// cacheRaster is a raster of two bands with 90 rows and 130 columns. The value
// of a cell tells its position, and every 11th holds no data.
func cacheRaster(t *testing.T, spec zarr.ArraySpec) (*chunkStore, *geozarr.Dataset) {
	t.Helper()
	ctx := t.Context()
	store := &chunkStore{MemoryStore: zarr.NewMemoryStore(), reads: map[string]int{}}
	root, err := zarr.CreateGroup(ctx, store, "", zarr.GroupSpec{Attributes: map[string]any{
		"proj:code": "EPSG:32632", "spatial:dimensions": []string{"y", "x"}, "spatial:shape": []int{90, 130},
		"spatial:transform": []float64{100, 0, 500_000, 0, -100, 5_400_000},
		"zarr_conventions":  []any{map[string]any{"name": "proj:"}, map[string]any{"name": "spatial:"}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	spec.Shape, spec.DimensionNames = []uint64{2, 90, 130}, []string{"band", "y", "x"}
	a, err := root.CreateArray(ctx, "elevation", spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	values := make([]int16, 2*90*130)
	for i := range values {
		if values[i] = int16(i); i%11 == 0 {
			values[i] = -9999
		}
	}
	data, err := zarr.FromValues(spec.Shape, a.DataType(), values)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Write(ctx, []uint64{0, 0, 0}, data); err != nil {
		t.Fatal(err)
	}
	ds, err := geozarr.Open(ctx, geozarr.StoreSource(store), "")
	if err != nil {
		t.Fatal(err)
	}
	return store, ds
}

func openRaster(t *testing.T, ds *geozarr.Dataset, opts RasterOptions) *Raster {
	t.Helper()
	if opts.At == nil {
		opts.At = map[string]uint64{"band": 1}
	}
	s, err := NewRaster(t.Context(), ds, "elevation", &opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func sameValues(a, b []float64) bool {
	return slices.EqualFunc(a, b, func(x, y float64) bool { return x == y || math.IsNaN(x) && math.IsNaN(y) })
}

// Regions read through a cache of any size equal those read without one.
func TestBlockCacheValues(t *testing.T) {
	noData := -9999.0
	scaled := map[string]any{"scale_factor": 0.5, "add_offset": 100, "_FillValue": -9999}
	for _, c := range []struct {
		name string
		spec zarr.ArraySpec
		opts RasterOptions
	}{
		{"chunks", zarr.ArraySpec{ChunkShape: []uint64{1, 20, 32}, DataType: "int16"}, RasterOptions{}},
		{"no data", zarr.ArraySpec{ChunkShape: []uint64{2, 20, 32}, DataType: "int16"}, RasterOptions{NoData: &noData}},
		{"scaled", zarr.ArraySpec{ChunkShape: []uint64{1, 31, 130}, DataType: "int16", Attributes: scaled}, RasterOptions{}},
		{"shards", zarr.ArraySpec{ChunkShape: []uint64{1, 15, 13}, ShardShape: []uint64{2, 45, 65}, DataType: "float32"}, RasterOptions{}},
		{"strips", zarr.ArraySpec{ChunkShape: []uint64{1, 1, 130}, DataType: "float64"}, RasterOptions{}},
		{"one chunk", zarr.ArraySpec{ChunkShape: []uint64{2, 100, 200}, DataType: "float32"}, RasterOptions{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, ds := cacheRaster(t, c.spec)
			plain := openRaster(t, ds, c.opts)
			for _, limit := range []int64{1, 6000, 40_000, 1 << 20} {
				cache := NewBlockCache(limit)
				c.opts.Cache = cache
				cached := openRaster(t, ds, c.opts)
				var wg sync.WaitGroup
				for worker := range uint64(3) {
					wg.Go(func() {
						rng := rand.New(rand.NewPCG(worker, uint64(limit)))
						for range 60 {
							row, col := rng.IntN(90), rng.IntN(130)
							rows, cols := 1+rng.IntN(min(40, 90-row)), 1+rng.IntN(min(60, 130-col))
							want, err := plain.read(t.Context(), row, col, rows, cols)
							if err != nil {
								t.Error(err)
								return
							}
							got, err := cached.read(t.Context(), row, col, rows, cols)
							if err != nil || !sameValues(got, want) {
								t.Errorf("limit %d, %d x %d cells at %d, %d differ: %v", limit, rows, cols, row, col, err)
								return
							}
							for i := range got {
								got[i] = -1 // the caller's own
							}
						}
					})
				}
				wg.Wait()
				if cache.used > cache.max || len(cache.loads) != 0 || len(cache.blocks) != cache.lru.Len() {
					t.Errorf("%d bytes in %d blocks, over %d; %d loads", cache.used, len(cache.blocks), cache.max, len(cache.loads))
				}
			}
		})
	}
}

// Fills that run at the same time fetch each chunk of the raster once, also if
// the raster is opened again with the same key. Without a cache, and with one
// that can't hold the chunks of a fill, they fetch what they need each time.
func TestBlockCacheFetchesOnce(t *testing.T) {
	store, ds := cacheRaster(t, zarr.ArraySpec{ChunkShape: []uint64{1, 45, 65}, DataType: "int16"})
	fill := func(opts RasterOptions) map[string]int {
		clear(store.reads)
		var wg sync.WaitGroup
		for i := range 9 {
			wg.Go(func() {
				s := openRaster(t, ds, opts)
				row, col := 10+20*(i/3), 20+30*(i%3)
				if _, err := s.read(t.Context(), row, col, 20, 30); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return maps.Clone(store.reads)
	}
	most := func(reads map[string]int) int { return slices.Max(slices.Collect(maps.Values(reads))) }
	plain := fill(RasterOptions{})
	if len(plain) != 4 || most(plain) < 4 {
		t.Fatalf("without a cache: %v", plain)
	}
	cache := NewBlockCache(1 << 20)
	if got := fill(RasterOptions{Cache: cache, CacheKey: "tile"}); len(got) != 4 || most(got) != 1 {
		t.Errorf("with a cache: %v", got)
	}
	if got := fill(RasterOptions{Cache: cache, CacheKey: "tile"}); len(got) != 0 {
		t.Errorf("opened again: %v", got)
	}
	if got := fill(RasterOptions{Cache: cache, CacheKey: "other"}); len(got) != 4 {
		t.Errorf("another raster: %v", got)
	}

	// Of the four chunks, any that the cache has already are not read again.
	for have := range 1 << 4 {
		s := openRaster(t, ds, RasterOptions{Cache: NewBlockCache(1 << 20)})
		clear(store.reads)
		for i := range 4 {
			if have>>i&1 == 1 {
				if _, err := s.read(t.Context(), i/2*45, i%2*65, 45, 65); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, err := s.read(t.Context(), 40, 60, 10, 10); err != nil || len(store.reads) != 4 || most(store.reads) != 1 {
			t.Errorf("with chunks %04b in the cache: %v, %v", have, store.reads, err)
		}
	}
	if got := fill(RasterOptions{Cache: NewBlockCache(5000)}); !maps.Equal(got, plain) {
		t.Errorf("with a small cache: %v, without: %v", got, plain)
	}
}

// A load that fails is not kept, and another caller that waits for the same
// chunk loads it itself.
func TestBlockCacheFailedLoad(t *testing.T) {
	store, ds := cacheRaster(t, zarr.ArraySpec{ChunkShape: []uint64{2, 90, 130}, DataType: "int16"})
	s := openRaster(t, ds, RasterOptions{Cache: NewBlockCache(1 << 20)})
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	store.onChunk = func(ctx context.Context, _ string) error {
		store.mu.Lock()
		store.onChunk = nil
		store.mu.Unlock()
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	first := make(chan error, 1)
	go func() {
		_, err := s.read(ctx, 0, 0, 10, 10)
		first <- err
	}()
	<-started
	second := make(chan error, 1)
	go func() {
		got, err := s.read(t.Context(), 0, 0, 1, 3)
		if err == nil && !sameValues(got, []float64{11700, 11701, 11702}) {
			err = fmt.Errorf("read %v", got)
		}
		second <- err
	}()
	// A caller that gives up while it waits returns at once.
	gone, giveUp := context.WithCancel(t.Context())
	giveUp()
	if _, err := s.read(gone, 0, 0, 1, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("gave up with %v", err)
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("the canceled read returned %v", err)
	}
	if err := <-second; err != nil {
		t.Errorf("the other read failed: %v", err)
	}
}
