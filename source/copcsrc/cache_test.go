package copcsrc_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/grid"
	"github.com/solomonsealed/copc-go/las"
	"github.com/solomonsealed/icechunk-utm/source/copcsrc"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

// nodeStore counts the reads of each part of a file, and calls onRead before one.
type nodeStore struct {
	*zarr.MemoryStore
	mu     sync.Mutex
	reads  map[int64]int // by offset
	onRead func(context.Context) error
}

func (s *nodeStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.mu.Lock()
	s.reads[r.Offset]++
	onRead := s.onRead
	s.mu.Unlock()
	if onRead != nil {
		if err := onRead(ctx); err != nil {
			return nil, false, err
		}
	}
	return s.MemoryStore.Get(ctx, key, r)
}

func countedCloud(t *testing.T) (*nodeStore, *copc.File, []copc.Entry) {
	t.Helper()
	s := &nodeStore{MemoryStore: cloudStore(t), reads: map[int64]int{}}
	f, err := copc.Open(t.Context(), s, "out.copc.laz", nil)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := f.Nodes(t.Context(), copc.Query{})
	if err != nil || len(nodes) < 5 {
		t.Fatalf("%d nodes, %v", len(nodes), err)
	}
	return s, f, nodes
}

// Windows that are filled at the same time read each node once if the cache
// holds them all, also for two sources that share it. The cells are the same
// with a cache of any size.
func TestCache(t *testing.T) {
	store, f, nodes := countedCloud(t)
	sources := func(c *copcsrc.Cache) []*copcsrc.Source {
		var out []*copcsrc.Source
		for _, o := range []copcsrc.Options{
			{Stat: grid.Count},
			{Stat: grid.Min, Fields: las.Classification, Keep: ground},
			{Stat: grid.Mean, Fields: las.Returns},
		} {
			o.Cache = c
			s, err := copcsrc.New(f, &o)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	box, err := sources(nil)[0].BoundsAt(t.Context(), space.M1)
	if err != nil {
		t.Fatal(err)
	}
	var windows []space.Window
	for _, w := range space.Cover(box, space.M1) {
		if w.Zone != 33 {
			continue
		}
		for row := uint64(0); row < w.Rows; row += 110 {
			for col := uint64(0); col < w.Cols; col += 130 {
				p := w
				p.Row, p.Col, p.Rows, p.Cols = w.Row+row, w.Col+col, min(110, w.Rows-row), min(130, w.Cols-col)
				windows = append(windows, p)
			}
		}
	}
	// fill returns the cells of all windows, and how often each node was read.
	fill := func(sources ...*copcsrc.Source) (cells [][]float64, reads []int) {
		clear(store.reads)
		for _, s := range sources {
			first := len(cells)
			cells = append(cells, make([][]float64, len(windows))...)
			var wg sync.WaitGroup
			for i, w := range windows {
				wg.Go(func() {
					values, valid := make([]float64, w.Len()), make([]bool, w.Len())
					if err := s.Fill(t.Context(), w, values, valid); err != nil {
						t.Error(err)
					}
					for j, ok := range valid {
						if !ok {
							values[j] = -1
						}
					}
					cells[first+i] = values
				})
			}
			wg.Wait()
		}
		for _, e := range nodes {
			reads = append(reads, store.reads[int64(e.Offset)])
		}
		return cells, reads
	}
	want, without := fill(sources(copcsrc.NewCache(0))...)
	if slices.Max(without) < 3*len(windows)/2 {
		t.Fatalf("%d windows without a cache read the nodes %v times", len(windows), without)
	}
	same := func(name string, got [][]float64) {
		t.Helper()
		if !slices.EqualFunc(got, want, slices.Equal[[]float64]) {
			t.Errorf("%s: other cells", name)
		}
	}
	// The sources need three sets of columns: the second and the third read the
	// nodes again, and from then on they have the columns of all.
	shared := copcsrc.NewCache(64 << 20)
	got, reads := fill(sources(shared)...)
	same("shared", got)
	if slices.Min(reads) != 3 || slices.Max(reads) != 3 {
		t.Errorf("three sources that share a cache read the nodes %v times", reads)
	}
	got, reads = fill(sources(shared)...)
	same("shared again", got)
	if slices.Max(reads) != 0 {
		t.Errorf("sources that find all columns read the nodes %v times", reads)
	}
	got, reads = fill(sources(nil)...)
	same("default", got)
	if slices.Max(reads) != 3 {
		t.Errorf("sources with a cache of their own read the nodes %v times", reads)
	}
	got, reads = fill(sources(copcsrc.NewCache(200_000))...)
	same("small", got)
	if most := slices.Max(reads); most <= 3 || most > slices.Max(without) {
		t.Errorf("a small cache reads the nodes %v times, none %v times", reads, without)
	}
}

// A window that gives up does not fail another one that waits for its node.
func TestCacheCanceledLoad(t *testing.T) {
	store, f, _ := countedCloud(t)
	s, err := copcsrc.New(f, &copcsrc.Options{Stat: grid.Count})
	if err != nil {
		t.Fatal(err)
	}
	box, err := s.BoundsAt(t.Context(), space.M1)
	if err != nil {
		t.Fatal(err)
	}
	w := space.Cover(box, space.M1)[0]
	fill := func(ctx context.Context) error {
		return s.Fill(ctx, w, make([]float64, w.Len()), make([]bool, w.Len()))
	}
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	store.onRead = func(ctx context.Context) error {
		store.mu.Lock()
		store.onRead = nil
		store.mu.Unlock()
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- fill(ctx) }()
	<-started
	go func() { second <- fill(t.Context()) }()
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("the canceled window returned %v", err)
	}
	if err := <-second; err != nil {
		t.Errorf("the other window failed: %v", err)
	}
}
