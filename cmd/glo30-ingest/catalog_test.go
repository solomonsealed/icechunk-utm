package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/space"
)

func TestSampleScope(t *testing.T) {
	for _, invalid := range []string{"0,0,180,90", "1,1,1,2", "0,0,NaN,1", "0,0,0.1,2", "0,0,2,0.1", "0,90,1,91"} {
		if _, err := parseSample(invalid); err == nil {
			t.Fatalf("accepted %q as a bounded sample", invalid)
		}
	}
	clip, err := parseSample("179.99,0,-179.99,0.01")
	if err != nil {
		t.Fatal(err)
	}
	boxes := []space.Box{{West: 179, East: -179, South: -0.5, North: 0.5}, {West: 20, East: 21, South: 0, North: 1}}
	want := []space.Box{{West: 179.99, East: 180, South: 0, North: 0.01}, {West: -180, East: -179.99, South: 0, North: 0.01}}
	if got := clipCoverage(boxes, clip); !slices.Equal(got, want) {
		t.Fatalf("wrapped intersection: %v, want %v", got, want)
	}
	for _, lon := range []float64{180, -180, 179.995, -179.995} {
		if !insideSample(clip, lon, 0.005) {
			t.Fatalf("longitude %v should be in sample", lon)
		}
	}
	if insideSample(clip, 179.8, 0.005) || insideSample(clip, 180, -1) || insideSample(clip, 180, math.NaN()) || !insideSample(want[1], 180, 0.005) || !insideSample(want[0], -180, 0.005) {
		t.Fatal("antimeridian or latitude sample mask is wrong")
	}
}

func TestExactSampleBoundary(t *testing.T) {
	layout := space.Layout{Zone: 34, Level: space.M25}
	x, y, err := layout.Zone.CRS().Forward(23.999, 70.5)
	if err != nil {
		t.Fatal(err)
	}
	row, col, ok := layout.CellOf(x, y)
	if !ok {
		t.Fatal("sample centre outside zone")
	}
	w := space.Window{Zone: 34, Level: space.M25, Row: row, Col: col, Rows: 1, Cols: 1}
	g := w.Grid()
	x, y = g.Centre(0, 0)
	lon, lat, err := g.CRS.Inverse(x, y)
	if err != nil {
		t.Fatal(err)
	}
	// These boundaries differ by a tiny fraction of a destination cell,
	// well below the sampling mesh's spatial tolerance.
	for _, test := range []struct {
		west  float64
		valid bool
	}{{lon, true}, {lon + 1e-10, false}, {lon - 1e-10, true}} {
		v := []bool{true}
		b := space.Box{West: test.west, East: lon + 0.001, South: lat - 0.001, North: lat + 0.001}
		if err := maskSample(t.Context(), w, b, v); err != nil || v[0] != test.valid {
			t.Fatalf("boundary %.12f: got %v want %v (%v)", test.west, v[0], test.valid, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func rangeRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Range", "bytes=0-3")
	r.Header.Set("If-Match", `"locked"`)
	r.Header.Set("Accept-Encoding", "identity")
	return r
}

func TestRemoteRangeBudget(t *testing.T) {
	u, _ := url.Parse("https://example.com/bucket")
	var calls atomic.Int64
	b := &rangeBudget{endpoint: u, limits: remoteLimits{Requests: 2, ReservedBytes: 10}, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 2 {
			return nil, fmt.Errorf("fixture failed")
		}
		return &http.Response{StatusCode: 206, Body: io.NopCloser(strings.NewReader("oversized body"))}, nil
	})}
	bad := rangeRequest(t, "https://example.com/bucket/tile")
	bad.Header.Del("Range")
	if _, err := b.RoundTrip(bad); err == nil {
		t.Fatal("accepted full read")
	}
	bad = rangeRequest(t, "https://other.example/bucket/tile")
	if _, err := b.RoundTrip(bad); err == nil {
		t.Fatal("accepted foreign endpoint")
	}
	bad = rangeRequest(t, "https://example.com/bucket/tile")
	bad.Header.Del("If-Match")
	if _, err := b.RoundTrip(bad); err == nil {
		t.Fatal("accepted unpinned read")
	}
	resp, err := b.RoundTrip(rangeRequest(t, "https://example.com/bucket/tile"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || len(body) != 5 {
		t.Fatalf("body bound %d, %v", len(body), err)
	}
	resp.Body.Close()
	if _, err := b.RoundTrip(rangeRequest(t, "https://example.com/bucket/tile")); err == nil {
		t.Fatal("failed request should fail")
	}
	if _, err := b.RoundTrip(rangeRequest(t, "https://example.com/bucket/tile")); err == nil {
		t.Fatal("cap did not reject next request")
	}
	if got := b.totals(); got != (remoteUsage{Requests: 2, ReservedBytes: 10, ReadBytes: 5}) || calls.Load() != 2 {
		t.Fatalf("budget accounting %+v, %d calls", got, calls.Load())
	}
	// Concurrent reservations cannot overrun either limit.
	b = &rangeBudget{limits: remoteLimits{Requests: 50, ReservedBytes: 60}}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { _ = b.reserve(5) })
	}
	wg.Wait()
	if got := b.totals(); got.Requests != 12 || got.ReservedBytes != 60 {
		t.Fatalf("concurrent reservation %+v", got)
	}
}

func sampleCaps() limits {
	return limits{InputBytes: 6 << 20, Chunks: 100, OutputBytes: 16 << 20, Objects: 256, Timeout: 5 * time.Minute}
}
func sampleRemote() remoteLimits {
	return remoteLimits{Requests: 128, ReservedBytes: 32 << 20, Concurrency: 2, Tiles: 16, CacheTiles: 8, RequestTime: 30 * time.Second}
}

func TestCatalogRefusalBeforeWrites(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("If-Match") != `"locked"` || r.Header.Get("Range") == "" {
			t.Error("request is not pinned")
		}
		w.WriteHeader(http.StatusPreconditionFailed)
	}))
	defer server.Close()
	key := "Copernicus_DSM_COG_10_N70_00_E023_00_DEM"
	catalog := []byte(fmt.Sprintf("{\"key\":\"%s/%s.tif\",\"size\":65536,\"etag\":\"locked\",\"modified\":\"2022-05-09T00:00:00Z\",\"lat\":70,\"lon\":23}\n", key, key))
	path := filepath.Join(t.TempDir(), "catalog.jsonl")
	if err := os.WriteFile(path, catalog, 0600); err != nil {
		t.Fatal(err)
	}
	caps := sampleCaps()
	c := catalogPlan{SHA256: digest(catalog), Endpoint: server.URL, Box: space.Box{West: 23.49, South: 70.49, East: 23.50, North: 70.50}, ChunkCells: 250, Remote: sampleRemote()}
	src, actual, _, err := newCatalogSource(t.Context(), path, c, caps, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	p, err := buildCatalogPlan(t.Context(), src, actual, caps)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("metadata-only plan made an HTTP request")
	}
	root := filepath.Join(t.TempDir(), "world")
	changed := *p
	changed.NativeChunks++
	other, _ := json.Marshal(&changed)
	if _, err := runCatalog(t.Context(), root, path, &changed, other, server.Client().Transport); err == nil || calls.Load() != 0 {
		t.Fatalf("changed plan got through preflight: %v, calls %d", err, calls.Load())
	}
	if err := os.WriteFile(path, append(slices.Clone(catalog), '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCatalog(t.Context(), root, path, p, lock, server.Client().Transport); err == nil || calls.Load() != 0 {
		t.Fatalf("changed catalog got through preflight: %v, calls %d", err, calls.Load())
	}
	if err := os.WriteFile(path, catalog, 0600); err != nil {
		t.Fatal(err)
	}
	if res, err := runCatalog(t.Context(), root, path, p, lock, server.Client().Transport); err == nil || res.Remote.Requests != 1 || calls.Load() != 1 {
		t.Fatalf("stale ETag not refused: %+v, %v, calls %d", res, err, calls.Load())
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed preflight created output: %v", err)
	}
	// The same pinned read refusal must not change even a pre-existing local directory.
	foreign := t.TempDir()
	if err := os.WriteFile(filepath.Join(foreign, "keep"), []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	before := fileDigests(t, foreign)
	if _, err := runCatalog(t.Context(), foreign, path, p, lock, server.Client().Transport); err == nil || !reflect.DeepEqual(before, fileDigests(t, foreign)) {
		t.Fatalf("stale input changed output: %v", err)
	}
}

type interruptedCatalog struct {
	*scopedCatalog
	cancel context.CancelFunc
}

func (s *interruptedCatalog) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	if w.Zone == 35 {
		s.cancel()
		return context.Canceled
	}
	return s.scopedCatalog.Fill(ctx, w, dst, valid)
}

// Explicit opt-in public reads from the fully locked catalog. The sample
// straddles the real 24°E UTM seam near 70.5°N. Each of the three attempts
// has an independent finite transport budget; all output is a t.TempDir.
func TestPublicCatalogSampleResume(t *testing.T) {
	catalog := os.Getenv("UTM_GLO30_CATALOG")
	if catalog == "" || os.Getenv("UTM_LIVE") == "" {
		t.Skip("set UTM_GLO30_CATALOG and UTM_LIVE for bounded public catalog readback")
	}
	const sha = "60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942"
	ctx := t.Context()
	args := []string{"catalog-plan", "-catalog", catalog, "-catalog-sha256", sha, "-bbox", "23.997,70.498,24.003,70.502", "-chunk-cells", "250",
		"-max-input-bytes", "6291456", "-max-chunks", "100", "-max-repo-bytes", "16777216", "-max-repo-objects", "256", "-timeout", "5m",
		"-max-remote-requests", "128", "-max-remote-bytes", "33554432", "-max-remote-concurrency", "2", "-max-tiles-per-window", "16", "-cache-tiles", "8", "-request-timeout", "30s"}
	var out bytes.Buffer
	if err := run(ctx, args, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	lock := out.Bytes()
	var p ingestPlan
	if err := decodeJSON(lock, &p); err != nil || !slices.Equal(p.Zones, []space.Zone{34, 35}) {
		t.Fatalf("catalog plan %+v, %v", p, err)
	}
	t.Logf("plan %s: catalog %d tiles (%d bytes metadata), zones %v, native candidates %d, overview bound %d", digest(lock), p.Catalog.CatalogTiles, p.Catalog.CatalogBytes, p.Zones, p.NativeChunks, p.OverviewBound)
	planPath := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planPath, lock, 0600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "world")
	firstCtx, cancel := context.WithTimeout(ctx, p.Limits.Timeout)
	defer cancel()
	transport := publicTransport()
	defer transport.CloseIdleConnections()
	src, actual, budget, err := newCatalogSource(firstCtx, catalog, *p.Catalog, p.Limits, transport)
	if err != nil {
		t.Fatal(err)
	}
	want, err := buildCatalogPlan(firstCtx, src, actual, p.Limits)
	if err != nil || exactPlan(&p, want) != nil {
		t.Fatalf("plan changed: %v", err)
	}
	if err := preflightCatalog(firstCtx, src, &p); err != nil {
		t.Fatal(err)
	}
	cut, stop := context.WithCancel(firstCtx)
	defer stop()
	partial, err := executeLocal(cut, root, &p, lock, &interruptedCatalog{src, stop})
	if !errors.Is(err, context.Canceled) || partial == nil || partial.Ingest == nil || len(partial.Ingest.Snapshots) != 1 || partial.Ingest.Chunks["34"] == 0 {
		t.Fatalf("interrupted public sample: %+v, %v", partial, err)
	}
	t.Logf("attempt 1: zone 34 committed %d chunks, remote %+v", partial.Ingest.Chunks["34"], budget.totals())
	runArgs := []string{"run", "-catalog", catalog, "-plan", planPath, "-plan-sha256", digest(lock), "-repo", root}
	out.Reset()
	if err := run(ctx, runArgs, &out, io.Discard); err != nil {
		t.Fatalf("resume %s: %v", out.String(), err)
	}
	var res runResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Ingest == nil || !slices.Equal(res.Ingest.Skipped, []space.Zone{34}) || res.Ingest.Chunks["35"] == 0 || res.Overview == nil || res.Remote == nil {
		t.Fatalf("resume %+v %v", res, err)
	}
	t.Logf("attempt 2: zone 35 committed %d chunks, overviews %v, remote %+v; final %s", res.Ingest.Chunks["35"], res.Overview.Chunks, *res.Remote, res.FinalSnapshot)
	db, err := utmdb.Open(ctx, storage.NewLocal(root), nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtTag(res.FinalTag))
	if err != nil {
		t.Fatal(err)
	}
	counts := map[space.Zone]int{}
	for _, win := range p.Windows {
		for w := range win.Chunks(p.chunkCells()) {
			piece, err := r.ReadWindow(ctx, layerName, w, nil)
			if err != nil {
				t.Fatal(err)
			}
			g := w.Grid()
			for i, value := range piece.Float64s() {
				if math.IsNaN(value) {
					continue
				}
				x, y := g.Centre(i/int(w.Cols), i%int(w.Cols))
				lon, lat, err := g.CRS.Inverse(x, y)
				if err != nil || !insideSample(p.Catalog.Box, lon, lat) || math.IsInf(value, 0) {
					t.Fatalf("outside sample or invalid finite value at %v %d", w, i)
				}
				counts[w.Zone]++
			}
		}
	}
	if counts[34] == 0 || counts[35] == 0 {
		t.Fatalf("empty side in tagged sample: %v", counts)
	}
	t.Logf("tagged sample valid cells: %v", counts)
	before := fileDigests(t, root)
	out.Reset()
	if err := run(ctx, runArgs, &out, io.Discard); err != nil || !reflect.DeepEqual(before, fileDigests(t, root)) {
		t.Fatalf("idempotent rerun altered data: %s %v", out.String(), err)
	}
	var repeat runResult
	if err := json.Unmarshal(out.Bytes(), &repeat); err != nil || repeat.FinalSnapshot != res.FinalSnapshot || repeat.Ingest != nil || repeat.Overview != nil || repeat.Remote == nil {
		t.Fatalf("repeat %+v %v", repeat, err)
	}
	t.Logf("attempt 3: idempotent remote preflight %+v; repo %d bytes and %d reserved objects", *repeat.Remote, repeat.RepositoryBytes, repeat.RepositoryObjects)
}
