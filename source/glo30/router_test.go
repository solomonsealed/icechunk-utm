package glo30

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	"github.com/solomonsealed/geozarr-go/cogsrc"
	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

// Generate a small compressed COG with the actual public polar tile shape
// and post registration. The sample field is smooth and entirely valid.
type tilePixels struct{ base float32 }

func (tilePixels) Levels() []cog.Size { return nil }
func (p tilePixels) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	data := make([]byte, w.Width*w.Height*4)
	for y := range w.Height {
		for x := range w.Width {
			v := p.base + float32(w.Row+y)*0.01 + float32(w.Col+x)*0.001
			binary.LittleEndian.PutUint32(data[(y*w.Width+x)*4:], math.Float32bits(v))
		}
	}
	return &zarr.NDArray{Shape: []uint64{1, uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("float32"), Data: data}, nil
}

func realFixture(t *testing.T, record glo30catalog.Tile) ([]byte, glo30catalog.Tile) {
	t.Helper()
	return writeFixture(t, record, tilePixels{base: float32(*record.Lon + 100)})
}

func writeFixture(t *testing.T, record glo30catalog.Tile, pixels cog.Source) ([]byte, glo30catalog.Tile) {
	t.Helper()
	data, record := writeFixtureBlock(t, record, pixels, 128)
	if len(data) < 16<<10 {
		t.Fatalf("COG should exceed the initial metadata read, got %d bytes", len(data))
	}
	return data, record
}

func writeFixtureBlock(t *testing.T, record glo30catalog.Tile, pixels cog.Source, blockSize int) ([]byte, glo30catalog.Tile) {
	t.Helper()
	tile := Tile{Lat: *record.Lat, Lon: *record.Lon}
	p := filepath.Join(t.TempDir(), "tile.tif")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	dx, dy := 1/float64(tile.columns()), 1.0/3600
	spec := cog.Spec{
		Width: tile.columns(), Height: 3600, Bands: 1, BlockSize: blockSize, DataType: "float32",
		EPSG: 4326, PixelIsPoint: true, Compress: cog.Deflate, NoData: math.NaN(),
		Transform: [6]float64{float64(tile.Lon) - dx/2, dx, 0, float64(tile.Lat+1) + dy/2, 0, -dy},
		Overviews: cog.Overviews{Mode: cog.OverviewsNone}, Concurrency: 2,
	}
	writeErr := cog.Write(t.Context(), cog.NewFileOutput(f), spec, pixels)
	if closeErr := f.Close(); writeErr != nil || closeErr != nil {
		t.Fatalf("fixture write %v, close %v", writeErr, closeErr)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	record.Size = uint64(len(data))
	return data, record
}

func TestLazyRouter(t *testing.T) {
	firstBytes, first := realFixture(t, testRecord(-86, 0))
	secondBytes, second := realFixture(t, testRecord(-86, 2))
	absent := testRecord(0, 0) // locked but deliberately not served
	c := testCatalog(t, first, second, absent)
	served := map[string][]byte{first.Key: firstBytes, second.Key: secondBytes}
	var gets atomic.Int64
	var stale atomic.Bool
	var blocked atomic.Bool
	started, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gets.Add(1)
		key := strings.TrimPrefix(req.URL.Path, "/tiles/")
		if req.Method != "GET" || req.Header.Get("If-Match") != `"catalog-tag"` || !strings.HasPrefix(req.Header.Get("Range"), "bytes=") {
			t.Error("expected a pinned range GET")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if key == second.Key && stale.Load() {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if data := served[key]; data != nil {
			if blocked.Load() && key == first.Key {
				once.Do(func() { close(started) })
				select {
				case <-unblock:
				case <-req.Context().Done():
					return
				}
			}
			w.Header().Set("ETag", `"catalog-tag"`)
			http.ServeContent(w, req, "tile.tif", time.Time{}, bytes.NewReader(data))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer s.Close()
	opts := &Options{Endpoint: s.URL + "/tiles", Client: s.Client(), CacheTiles: 1, MaxWindows: 2, MaxRequests: 1}
	r, err := NewRouter(t.Context(), c, opts)
	if err != nil {
		t.Fatal(err)
	}
	firstWindow := windowAt(t, space.UPSSouth, 0.5, -85.5, 4)
	secondWindow := windowAt(t, space.UPSSouth, 2.5, -85.5, 4)
	missingWindow := windowAt(t, space.UPSSouth, 4.5, -85.5, 4)
	if _, err := r.CoverageAt(t.Context(), space.M25); err != nil || gets.Load() != 0 {
		t.Fatalf("constructing coverage opened COGs: %v, %d", err, gets.Load())
	}
	if err := r.WithWindow(t.Context(), missingWindow, func(ts []TileRaster) error {
		if len(ts) != 0 {
			t.Fatal("unlisted tile selected")
		}
		return nil
	}); err != nil || gets.Load() != 0 {
		t.Fatalf("missing catalog entry made requests: %v, %d", err, gets.Load())
	}

	// Two callers opening the same tile share the raster and one metadata
	// open, even when their requests arrive before a response is available.
	blocked.Store(true)
	results := make(chan *source.Raster, 2)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			errs <- r.WithWindow(t.Context(), firstWindow, func(ts []TileRaster) error {
				if len(ts) != 1 || ts[0].Key != first.Key {
					return fmt.Errorf("wrong tile set: %v", ts)
				}
				results <- ts[0].Raster
				return nil
			})
		}()
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("metadata request did not start")
	}
	close(unblock)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	a, b := <-results, <-results
	if a != b || r.lru.Len() != 1 {
		t.Fatal("shared raster was opened or cached twice")
	}
	openGets := gets.Load()
	if err := r.WithWindow(t.Context(), firstWindow, func(ts []TileRaster) error {
		if ts[0].Raster != a || gets.Load() != openGets {
			t.Fatal("cached raster made an extra metadata request")
		}
		v, valid := make([]float64, firstWindow.Len()), make([]bool, firstWindow.Len())
		if err := ts[0].Raster.Fill(t.Context(), firstWindow, v, valid); err != nil {
			return err
		}
		for i := range v {
			if !valid[i] || !(v[i] > 100 && v[i] < 140) {
				return fmt.Errorf("bad filled cell %d: %g/%t", i, v[i], valid[i])
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if gets.Load() <= openGets {
		t.Fatal("expected actual post-open raster data reads")
	}
	visit := func(ts []TileRaster) error {
		if len(ts) != 1 {
			return fmt.Errorf("want one tile, got %d", len(ts))
		}
		return nil
	}
	if err := r.WithWindow(t.Context(), secondWindow, visit); err != nil {
		t.Fatal(err)
	}
	if r.lru.Len() != 1 {
		t.Fatal("cache exceeded one raster")
	}
	reopenGets := gets.Load()
	if err := r.WithWindow(t.Context(), firstWindow, visit); err != nil || gets.Load() <= reopenGets {
		t.Fatalf("evicted tile did not reopen: %v", err)
	}
	stale.Store(true)
	if err := r.WithWindow(t.Context(), secondWindow, func([]TileRaster) error {
		t.Fatal("changed tile reached visitor")
		return nil
	}); err == nil || !strings.Contains(err.Error(), "412") {
		t.Fatalf("expected changed identity failure: %v", err)
	}
	stale.Store(false)
	if err := r.WithWindow(t.Context(), secondWindow, visit); err != nil {
		t.Fatalf("failed open poisoned retry: %v", err)
	}
	lockedMissing := windowAt(t, 31, 0.5, 0.5, 4)
	if err := r.WithWindow(t.Context(), lockedMissing, func([]TileRaster) error {
		t.Fatal("missing locked object reached visitor")
		return nil
	}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing expected object failure: %v", err)
	}

	// Window leases remain held through the callback, not only while metadata
	// is opening. Waiting callers can cancel without doing more I/O.
	waitOpts := *opts
	waitOpts.MaxWindows = 1
	waitRouter, err := NewRouter(t.Context(), c, &waitOpts)
	if err != nil {
		t.Fatal(err)
	}
	visiting, done, result := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		result <- waitRouter.WithWindow(t.Context(), firstWindow, func([]TileRaster) error {
			close(visiting)
			<-done
			return nil
		})
	}()
	select {
	case <-visiting:
	case err := <-result:
		t.Fatalf("first callback failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first callback did not start")
	}
	waitingGets := gets.Load()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	err = waitRouter.WithWindow(ctx, secondWindow, visit)
	cancel()
	close(done)
	if firstErr := <-result; firstErr != nil {
		t.Fatal(firstErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) || gets.Load() != waitingGets {
		t.Fatalf("waiting lease did not cancel cleanly: %v, requests %d", err, gets.Load()-waitingGets)
	}

	// A narrow native window spanning two separated tiles can be filled
	// with a one-tile cap by splitting it. Neither tile's interpolation
	// footprint intersects the other, so no individual cell needs both.
	w := windowAt(t, space.UPSSouth, 1.5, -85.5, 1000)
	w.Row += 499
	w.Rows = 2
	if tiles, err := r.Tiles(w); err != nil || len(tiles) != 2 {
		t.Fatalf("expected a window spanning two separated tiles: %d, %v", len(tiles), err)
	}
	tight := *opts
	tight.MaxTilesPerWindow = 1
	splitRouter, err := NewRouter(t.Context(), c, &tight)
	if err != nil {
		t.Fatal(err)
	}
	value, mask := make([]float64, w.Len()), make([]bool, w.Len())
	want, wantMask := make([]float64, w.Len()), make([]bool, w.Len())
	if err := r.Fill(t.Context(), w, want, wantMask); err != nil {
		t.Fatal(err)
	}
	if err := splitRouter.Fill(t.Context(), w, value, mask); err != nil {
		t.Fatal(err)
	}
	var populated int
	for i := range value {
		if mask[i] != wantMask[i] || mask[i] && value[i] != want[i] {
			t.Fatalf("tile-cap subdivision changed cell %d: %g/%t, %g/%t", i, value[i], mask[i], want[i], wantMask[i])
		}
		if mask[i] {
			populated++
		}
	}
	if populated == 0 || populated == len(value) {
		t.Fatal("test window should contain both data and missing coverage")
	}
}

// Callers that need the same tile share its opening, and its failure, also the
// timeout of an HTTP client, which looks like the end of a context. Only if the
// caller that opens the tile gives up does another one open it again.
func TestAbandonedOpen(t *testing.T) {
	data, record := realFixture(t, testRecord(-86, 0))
	c := testCatalog(t, record)
	store := zarr.NewMemoryStore()
	if err := store.Set(t.Context(), record.Key, data); err != nil {
		t.Fatal(err)
	}
	ds, err := cogsrc.Open(t.Context(), store, record.Key, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame := copernicusFrame()
	raster, err := source.NewRaster(t.Context(), ds, cogsrc.DataName, &source.RasterOptions{Frame: &frame})
	if err != nil {
		t.Fatal(err)
	}
	timeout := fmt.Errorf("Get %q: %w (Client.Timeout exceeded while awaiting headers)", "https://example.com/tile.tif", context.DeadlineExceeded)
	changed := errors.New("412 Precondition Failed")
	for _, tc := range []struct {
		name  string
		first func(context.Context) (context.Context, context.CancelFunc) // the context of the first caller
		err   error                                                       // of its open, after a second: nil for its context's
		opens int
	}{
		{"canceled", func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(time.Second, cancel)
			return ctx, cancel
		}, nil, 2},
		{"past its deadline", func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, time.Second)
		}, nil, 2},
		{"past its deadline, which the connection sees first", func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, time.Second)
		}, timeout, 2},
		{"client timeout", context.WithCancel, timeout, 1},
		{"changed tile", context.WithCancel, changed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opens := 0 // one at a time
				r, err := newRouter(t.Context(), c, 0, 0, 0, func(ctx context.Context, _ Tile) (*source.Raster, error) {
					if opens++; opens > 1 {
						time.Sleep(time.Second)
						return raster, nil
					}
					if tc.err != nil {
						time.Sleep(time.Second)
						return nil, tc.err
					}
					<-ctx.Done()
					return nil, ctx.Err()
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := tc.first(t.Context())
				defer cancel()
				firstErr := make(chan error, 1)
				go func() {
					_, err := r.get(ctx, 0)
					firstErr <- err
				}()
				synctest.Wait() // it opens the tile
				var wg sync.WaitGroup
				for range 8 {
					wg.Go(func() {
						v, err := r.get(t.Context(), 0)
						if tc.opens == 1 && !errors.Is(err, tc.err) || tc.opens == 2 && (v != raster || err != nil) {
							t.Errorf("a caller that waited got %p, %v", v, err)
						}
					})
				}
				// One that gives up while it waits returns at once.
				start := time.Now()
				short, stop := context.WithTimeout(t.Context(), time.Millisecond)
				defer stop()
				if _, err := r.get(short, 0); err != short.Err() || time.Since(start) != time.Millisecond {
					t.Errorf("a caller that gave up got %v after %s", err, time.Since(start))
				}
				if err := <-firstErr; err == nil {
					t.Error("the first caller got the tile")
				}
				wg.Wait()
				if opens != tc.opens {
					t.Errorf("%d opens, want %d", opens, tc.opens)
				}
			})
		})
	}
}
