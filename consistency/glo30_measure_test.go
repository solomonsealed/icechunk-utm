package consistency

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/internal/copernicuspilot"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/source/coghttp"
	"github.com/solomonsealed/icechunk-utm/space"
)

// These identities come from the immutable GLO-30 catalog in the capacity
// plan. Each box selects full candidate chunks; the source still supplies
// its actual validity throughout those chunks.
var glo30Samples = []struct {
	name, tile, etag string
	size             int64
	box              space.Box
}{
	{"kansas", "N38_00_W097", "5ce192582de3b7bd18e1c281789cd76f", 41271917,
		space.Box{West: -96.56, South: 38.46, East: -96.44, North: 38.54}},
	{"dolomites", "N46_00_E011", "668cf9fca3c4965d0a13c0d6d1e6aa24", 42921831,
		space.Box{West: 11.39, South: 46.51, East: 11.51, North: 46.59}},
	{"kvalsund-edge", "N70_00_E023", "32c7951a03959fd25f80fb37096d3a55", 9174937,
		space.Box{West: 23.91, South: 70.485, East: 23.995, North: 70.515}},
	{"greenland-cap-edge", "N83_00_W035", "86e7eedd82ddafabebbf6eabf17e64bf", 5437202,
		space.Box{West: -34.65, South: 83.96, East: -34.35, North: 83.99}},
	{"antarctica", "S85_00_E000", "929437501f1658e3355afcd969f3f727", 6811409,
		space.Box{West: 0.2, South: -84.53, East: 0.8, North: -84.47}},
}

// A separate opt-in avoids network use during the normal consistency run.
// The source is public and the Icechunk output is a test-owned local folder.
func TestGLO30Measurements(t *testing.T) {
	if os.Getenv("UTM_GLO30_MEASURE") != "1" {
		t.Skip("set UTM_GLO30_MEASURE=1 for bounded public-source local measurements")
	}
	budget := &measurementBudget{maxRequests: 3000, maxBytes: 256 << 20}
	for _, sample := range glo30Samples {
		for _, size := range []uint64{1000, 250} {
			t.Run(fmt.Sprintf("%s/%d", sample.name, size), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
				defer cancel()
				name := "Copernicus_DSM_COG_10_" + sample.tile + "_00_DEM"
				object := coghttp.Object{URL: "https://copernicus-dem-30m.s3.amazonaws.com/" + name + "/" + name + ".tif", ETag: sample.etag, Size: sample.size}
				before := budget.counts()
				client := &http.Client{Transport: &measurementTransport{base: http.DefaultTransport, budget: budget}, Timeout: 45 * time.Second}
				frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
				raster, err := coghttp.Open(ctx, object, client, &source.RasterOptions{Frame: &frame, At: map[string]uint64{"band": 0}})
				if err != nil {
					t.Fatal(err)
				}
				finish := measureGLO30(t, ctx, &measurementSource{Raster: raster, box: sample.box}, object, size, budget, before)
				finish.Sample = sample.name
				data, err := json.Marshal(finish)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("GLO30_MEASUREMENT %s", data)
			})
		}
	}
	t.Logf("public source budget used, including validation: %+v", budget.counts())
}

type measurementSource struct {
	*source.Raster
	box space.Box
}

func (s *measurementSource) CoverageAt(context.Context, space.Level) ([]space.Box, error) {
	return []space.Box{s.box}, nil
}

type rangeCounts struct {
	Requests int64 `json:"requests"`
	Bytes    int64 `json:"requested_bytes"`
}

// Reserve requests and requested bytes before forwarding. In particular a
// failing network request still uses its reservation; no retries bypass it.
type measurementBudget struct {
	mu                    sync.Mutex
	maxRequests, maxBytes int64
	used                  rangeCounts
}

func (b *measurementBudget) counts() rangeCounts {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

type measurementTransport struct {
	base   http.RoundTripper
	budget *measurementBudget
}

type measurementRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn measurementRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestGLO30MeasurementBudget(t *testing.T) {
	calls := 0
	transport := &measurementTransport{
		base: measurementRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return nil, fmt.Errorf("simulated transport failure")
		}),
		budget: &measurementBudget{maxRequests: 2, maxBytes: 10},
	}
	for _, interval := range []string{"bytes=0-5", "bytes=6-10", "bytes=6-9", "bytes=0-0", "bytes=1-", ""} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.invalid/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", interval)
		if _, err := transport.RoundTrip(req); err == nil {
			t.Fatal("expected a failure")
		}
	}
	if calls != 2 || transport.budget.counts() != (rangeCounts{Requests: 2, Bytes: 10}) {
		t.Fatalf("budget failed to reserve before requests: calls %d, counts %+v", calls, transport.budget.counts())
	}
}

func (t *measurementTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	interval, ok := strings.CutPrefix(req.Header.Get("Range"), "bytes=")
	first, last, found := strings.Cut(interval, "-")
	lo, e1 := strconv.ParseInt(first, 10, 64)
	hi, e2 := strconv.ParseInt(last, 10, 64)
	if !ok || !found || e1 != nil || e2 != nil || lo < 0 || hi < lo || hi-lo == math.MaxInt64 {
		return nil, fmt.Errorf("measurement: expected finite byte range")
	}
	n := hi - lo + 1
	b := t.budget
	b.mu.Lock()
	if b.used.Requests >= b.maxRequests || n > b.maxBytes-b.used.Bytes {
		b.mu.Unlock()
		return nil, fmt.Errorf("measurement: public source request budget exhausted")
	}
	b.used.Requests++
	b.used.Bytes += n
	b.mu.Unlock()
	return t.base.RoundTrip(req)
}

type levelMeasurement struct {
	Zone          string `json:"zone"`
	Level         string `json:"level"`
	Candidates    int    `json:"candidate_chunks"`
	Stored        int    `json:"stored_chunks"`
	ValidCells    int64  `json:"valid_cells"`
	RawBytes      int64  `json:"candidate_raw_bytes"`
	EncodedBytes  uint64 `json:"encoded_chunk_bytes"`
	InlineBytes   uint64 `json:"inline_chunk_bytes"`
	NativeObjects int    `json:"native_chunk_objects"`
	Manifests     int    `json:"manifests"`
	ManifestBytes int64  `json:"manifest_bytes"`
}

type localMeasurement struct {
	Sample      string                 `json:"sample"`
	ChunkSide   uint64                 `json:"chunk_side"`
	Source      rangeCounts            `json:"source"`
	NativeMS    float64                `json:"native_ms"`
	OverviewMS  float64                `json:"overview_ms"`
	NativeOps   copernicuspilot.Counts `json:"native_ops"`
	OverviewOps copernicuspilot.Counts `json:"overview_ops"`
	ColdReadMS  float64                `json:"cold_read_ms"`
	WarmReadMS  float64                `json:"warm_read_ms"`
	ColdReadOps copernicuspilot.Counts `json:"cold_read_ops"`
	WarmReadOps copernicuspilot.Counts `json:"warm_read_ops"`
	StoreFiles  int                    `json:"retained_objects"`
	StoreBytes  int64                  `json:"retained_bytes"`
	Levels      []levelMeasurement     `json:"levels"`
}

func measurementMS(start time.Time) float64 {
	return float64(time.Since(start)) / float64(time.Millisecond)
}

func opsSince(after, before copernicuspilot.Counts) copernicuspilot.Counts {
	return copernicuspilot.Counts{Gets: after.Gets - before.Gets, Puts: after.Puts - before.Puts,
		ReadBytes: after.ReadBytes - before.ReadBytes, WrittenBytes: after.WrittenBytes - before.WrittenBytes}
}

func measureGLO30(t *testing.T, ctx context.Context, src *measurementSource, object coghttp.Object, size uint64, budget *measurementBudget, before rangeCounts) localMeasurement {
	t.Helper()
	dir := t.TempDir()
	st := &pilotStore{Local: storage.NewLocal(dir)}
	db, err := utmdb.Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	windows := space.Cover(src.box, space.M25)
	zones := make([]space.Zone, 0, len(windows))
	for _, w := range windows {
		zones = append(zones, w.Zone)
	}
	if len(zones) == 0 {
		t.Fatal("sample covers no zones")
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "dem", DataType: "float32", Native: space.M25, SpatialChunk: size, Zones: zones, VerticalDatum: "EGM2008", Units: "m"}); err != nil {
		t.Fatal(err)
	}
	lock, err := json.Marshal(map[string]any{"object": object, "sample": src.box, "chunk_side": size, "native": "25m", "vertical": "EGM2008", "kernel": "bilinear"})
	if err != nil {
		t.Fatal(err)
	}
	report := localMeasurement{ChunkSide: size}
	startOps, start := st.counts(), time.Now()
	result, err := db.Ingest(ctx, utmdb.Patch{Layer: "dem", Source: src}, &utmdb.IngestOptions{Source: "glo30-measure", Lock: lock, Zones: zones})
	if err != nil {
		t.Fatal(err)
	}
	report.NativeMS, report.NativeOps = measurementMS(start), opsSince(st.counts(), startOps)
	if result.Tag == "" || len(result.Snapshots) != len(zones) {
		t.Fatalf("expected a committed ingest for every planned zone, got %+v", result)
	}
	end := budget.counts()
	report.Source = rangeCounts{Requests: end.Requests - before.Requests, Bytes: end.Bytes - before.Bytes}
	startOps, start = st.counts(), time.Now()
	res, err := db.RebuildOverviews(ctx, "dem", nil)
	if err != nil || res.Snapshot == (icechunk.SnapshotID{}) {
		t.Fatalf("overview rebuild: %+v, %v", res, err)
	}
	report.OverviewMS, report.OverviewOps = measurementMS(start), opsSince(st.counts(), startOps)
	version := icechunk.AtSnapshot(res.Snapshot)
	// Read the same 16x16 native window in each layout. A new DB handle
	// gives a fresh repository cache, although the OS disk cache is warm.
	primary := space.ZoneOf((src.box.West+src.box.East)/2, (src.box.South+src.box.North)/2)
	var small space.Window
	for _, w := range windows {
		if w.Zone == primary {
			rows, cols := min(w.Rows, 16), min(w.Cols, 16)
			small = space.Window{Zone: w.Zone, Level: w.Level, Row: w.Row + (w.Rows-rows)/2, Col: w.Col + (w.Cols-cols)/2, Rows: rows, Cols: cols}
		}
	}
	if small.Len() == 0 {
		t.Fatal("no primary read window")
	}
	startOps, start = st.counts(), time.Now()
	fresh, err := utmdb.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := fresh.Reader(ctx, version)
	if err != nil {
		t.Fatal(err)
	}
	cold, err := reader.ReadWindow(ctx, "dem", small, nil)
	if err != nil {
		t.Fatal(err)
	}
	report.ColdReadMS, report.ColdReadOps = measurementMS(start), opsSince(st.counts(), startOps)
	startOps, start = st.counts(), time.Now()
	warm, err := reader.ReadWindow(ctx, "dem", small, nil)
	if err != nil {
		t.Fatal(err)
	}
	report.WarmReadMS, report.WarmReadOps = measurementMS(start), opsSince(st.counts(), startOps)
	if string(cold.Values.Data) != string(warm.Values.Data) {
		t.Fatal("warm read differs from cold read")
	}
	checkMeasurementReadback(t, ctx, src, small, size, cold.Float64s())
	session, err := db.Repository().ReadonlySession(ctx, version)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range windows {
		indices := map[[2]uint64]bool{}
		for c := range w.Chunks(size) {
			indices[[2]uint64{c.Row / size, c.Col / size}] = true
		}
		for level := space.M25; ; {
			stats := measureLevel(t, ctx, st.Local, session, reader, w.Zone, level, size, indices)
			report.Levels = append(report.Levels, stats)
			parent, factor, ok := level.Parent()
			if !ok {
				break
			}
			next := map[[2]uint64]bool{}
			for index := range indices {
				next[[2]uint64{index[0] / uint64(factor), index[1] / uint64(factor)}] = true
			}
			indices, level = next, parent
		}
	}
	if err := fs.WalkDir(os.DirFS(dir), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || path == ".icechunk-go.lock" {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		report.StoreFiles++
		report.StoreBytes += info.Size()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return report
}

// The warp's projection mesh depends on the target window. Reproduce the
// original complete chunk fills before comparing the small readback window,
// so we also exercise the exact mesh that was used to write the snapshot.
// Validation reads are outside the measured ingest and local read timings.
func checkMeasurementReadback(t *testing.T, ctx context.Context, src *measurementSource, small space.Window, size uint64, got []float64) {
	t.Helper()
	populated := 0
	for part := range small.Chunks(size) {
		full := part.Chunk(size)
		want, valid := make([]float64, full.Len()), make([]bool, full.Len())
		if err := src.Fill(ctx, full, want, valid); err != nil {
			t.Fatal(err)
		}
		full.ClearUnheld(valid)
		for row := part.Row; row < part.Row+part.Rows; row++ {
			for col := part.Col; col < part.Col+part.Cols; col++ {
				i := (row-small.Row)*small.Cols + col - small.Col
				j := (row-full.Row)*full.Cols + col - full.Col
				if valid[j] && !math.IsNaN(want[j]) {
					if got[i] != float64(float32(want[j])) {
						t.Fatalf("native readback cell %d: %g, want %g", i, got[i], want[j])
					}
					populated++
				} else if !math.IsNaN(got[i]) {
					t.Fatalf("native readback cell %d: %g, want nodata", i, got[i])
				}
			}
		}
	}
	if populated == 0 {
		t.Fatal("native readback has no populated cells")
	}
}

func measureLevel(t *testing.T, ctx context.Context, st *storage.Local, s *icechunk.Session, reader *utmdb.Reader, zone space.Zone, level space.Level, size uint64, candidates map[[2]uint64]bool) levelMeasurement {
	t.Helper()
	stats := levelMeasurement{Zone: zone.String(), Level: level.String(), Candidates: len(candidates), RawBytes: int64(len(candidates)) * int64(size*size) * 4}
	path := fmt.Sprintf("/%s/dem/%s/dem", zone, level)
	node, err := s.Node(path)
	if err != nil || node.Array == nil {
		t.Fatalf("array %s: %v", path, err)
	}
	for _, manifest := range node.Array.Manifests {
		data, err := st.Get(ctx, "manifests/"+manifest.ID.String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		stats.Manifests++
		stats.ManifestBytes += int64(len(data))
	}
	for entry, err := range s.ChunkRefs(ctx, path) {
		if err != nil {
			t.Fatal(err)
		}
		index := [2]uint64{uint64(entry.Coords[0]), uint64(entry.Coords[1])}
		if !candidates[index] {
			t.Fatalf("unexpected chunk %s %v", path, index)
		}
		stats.Stored++
		stats.EncodedBytes += entry.Ref.Size()
		switch entry.Ref.Kind {
		case icechunk.InlineChunk:
			stats.InlineBytes += entry.Ref.Size()
		case icechunk.NativeChunk:
			stats.NativeObjects++
		default:
			t.Fatalf("unexpected chunk kind %s", entry.Ref.Kind)
		}
		w := (space.Window{Zone: zone, Level: level, Row: index[0] * size, Col: index[1] * size, Rows: 1, Cols: 1}).Chunk(size)
		piece, err := reader.ReadWindow(ctx, "dem", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range piece.Float64s() {
			if !math.IsNaN(v) {
				stats.ValidCells++
			}
		}
	}
	return stats
}
