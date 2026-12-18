package glo30

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

// A continuous non-flat plane on the actual source post coordinates gives
// an independent analytic reference. The two real-shaped tiles use different
// longitude spacings and have the public COG's east/south trimmed lattice.
type planeTile struct{ tile Tile }

func plane(lon, lat float64) float64 { return 150 + 40*lon + 60*(lat+80) }

func (planeTile) Levels() []cog.Size { return nil }
func (p planeTile) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	data := make([]byte, w.Width*w.Height*4)
	dx, dy := 1/float64(p.tile.columns()), 1.0/3600
	for y := range w.Height {
		lat := float64(p.tile.Lat+1) - float64(w.Row+y)*dy
		for x := range w.Width {
			lon := float64(p.tile.Lon) + float64(w.Col+x)*dx
			binary.LittleEndian.PutUint32(data[(y*w.Width+x)*4:], math.Float32bits(float32(plane(lon, lat))))
		}
	}
	return &zarr.NDArray{Shape: []uint64{1, uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("float32"), Data: data}, nil
}

// Restrict the test's catalog coverage to a named small box at the -80°
// UTM/UPS and source-resolution seam. The actual router selects and opens
// tiles, and the normal sparse planner and ingest path commit each zone.
type proofSource struct {
	*Router
	box   space.Box
	stop  context.CancelFunc
	fills map[space.Zone]int
}

func (p *proofSource) Bounds(ctx context.Context) (space.Box, error) { return p.box, ctx.Err() }
func (p *proofSource) CoverageAt(ctx context.Context, level space.Level) ([]space.Box, error) {
	boxes, err := p.Router.CoverageAt(ctx, level)
	if err != nil {
		return nil, err
	}
	var out []space.Box
	for _, b := range boxes {
		b = space.Box{West: max(b.West, p.box.West), East: min(b.East, p.box.East),
			South: max(b.South, p.box.South), North: min(b.North, p.box.North)}
		if b.West < b.East && b.South < b.North {
			out = append(out, b)
		}
	}
	return out, nil
}
func (p *proofSource) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	p.fills[w.Zone]++
	if p.fills[w.Zone] > 8 {
		return fmt.Errorf("test source exceeded eight fills per zone")
	}
	if p.stop != nil && w.Zone == space.UPSSouth {
		p.stop()
		return ctx.Err()
	}
	if err := p.Router.Fill(ctx, w, dst, valid); err != nil {
		return err
	}
	mesh := w.Grid().LonLat()
	for y := range int(w.Rows) {
		for x := range int(w.Cols) {
			lon, lat, ok := mesh.At(y, x)
			if !ok || lon < p.box.West || lon > p.box.East || lat < p.box.South || lat > p.box.North {
				valid[y*int(w.Cols)+x] = false
			}
		}
	}
	return nil
}

func TestMixedBandCatalogIngest(t *testing.T) {
	southRec, northRec := testRecord(-81, 0), testRecord(-80, 0)
	south, southRec := writeFixture(t, southRec, planeTile{Tile{Lat: -81, Lon: 0}})
	north, northRec := writeFixture(t, northRec, planeTile{Tile{Lat: -80, Lon: 0}})
	catalog := testCatalog(t, southRec, northRec)
	served := map[string][]byte{southRec.Key: south, northRec.Key: north}
	var requests, bytesRead atomic.Int64
	var stale atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		key := strings.TrimPrefix(req.URL.Path, "/")
		span, ok := strings.CutPrefix(req.Header.Get("Range"), "bytes=")
		var first, last int64
		if !ok || req.Header.Get("If-Match") != `"catalog-tag"` || req.Method != "GET" {
			t.Error("expected an identity-pinned range GET")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if n, err := fmt.Sscanf(span, "%d-%d", &first, &last); err != nil || n != 2 || first < 0 || last < first ||
			requests.Add(1) > 512 || bytesRead.Add(last-first+1) > 64<<20 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if stale.Load() && key == northRec.Key {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if body := served[key]; body != nil {
			w.Header().Set("ETag", `"catalog-tag"`)
			http.ServeContent(w, req, "tile.tif", time.Time{}, bytes.NewReader(body))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	clip := space.Box{West: 0.47, East: 0.53, South: -80.005, North: -79.995}
	zones := []space.Zone{31, space.UPSSouth}
	newSource := func() *proofSource {
		r, err := NewRouter(t.Context(), catalog, &Options{Endpoint: server.URL, Client: server.Client(), CacheTiles: 2, MaxWindows: 2, MaxRequests: 2})
		if err != nil {
			t.Fatal(err)
		}
		return &proofSource{Router: r, box: clip, fills: map[space.Zone]int{}}
	}
	ctx := t.Context()
	st := storage.NewLocal(t.TempDir())
	db, err := utmdb.Create(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", Native: space.M25,
		SpatialChunk: 250, VerticalDatum: "EGM2008", Zones: zones}); err != nil {
		t.Fatal(err)
	}
	before, err := db.Repository().LookupBranch(ctx, db.Branch)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := json.Marshal(struct {
		Catalog, Endpoint, Kernel, Vertical string
		GridVersion, ChunkCells             int
		Native                              string
		Clip                                space.Box
		Zones                               []space.Zone
	}{catalog.SHA256(), server.URL, "mixed-latitude-bilinear", "EGM2008", space.GridVersion, 250, "25m", clip, zones})
	if err != nil {
		t.Fatal(err)
	}
	const tag = "ingest/glo30-mixed/local"
	opts := &utmdb.IngestOptions{Source: "glo30-mixed", Lock: lock, Zones: zones, Tag: tag}
	cut := newSource()
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	cut.stop = cancel
	patch := utmdb.Patch{Layer: "dem", Source: cut}
	res, err := db.Ingest(canceled, patch, opts)
	if !errors.Is(err, context.Canceled) || res == nil || len(res.Snapshots) != 1 || res.Chunks[31] == 0 || cut.fills[space.UPSSouth] != 1 || res.Tag != "" {
		t.Fatalf("interrupted ingest %+v, fills %v, err %v", res, cut.fills, err)
	}
	first := res.Snapshots[31]
	if first == before || first == (icechunk.SnapshotID{}) {
		t.Fatal("UTM zone failed to commit")
	}
	key := utmdb.LockKey(opts.Source, fmt.Sprintf("%x", sha256.Sum256(lock)))
	if got, err := st.Get(ctx, key, nil); err != nil || !bytes.Equal(got, lock) {
		t.Fatalf("stored catalog lock differs: %v", err)
	}
	checkPartial := func() {
		t.Helper()
		if tip, err := db.Repository().LookupBranch(ctx, db.Branch); err != nil || tip != first {
			t.Fatalf("failed second zone changed tip: %v, %v", tip, err)
		}
		if tags, err := db.Repository().ListTags(ctx); err != nil || len(tags) != 0 {
			t.Fatalf("partial ingest has tag: %v, %v", tags, err)
		}
	}
	checkPartial()
	// Restart with the same lock and an expected object rejecting If-Match.
	// The completed zone stays committed, and the failed zone remains absent.
	db, err = utmdb.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	stale.Store(true)
	broken := newSource()
	patch.Source = broken
	res, err = db.Ingest(ctx, patch, opts)
	if err == nil || !strings.Contains(err.Error(), "412") || res == nil || broken.fills[31] != 0 || len(res.Snapshots) != 0 {
		t.Fatalf("identity failure did not stop pending zone: %+v, %v, fills %v", res, err, broken.fills)
	}
	checkPartial()
	stale.Store(false)
	resume := newSource()
	patch.Source = resume
	res, err = db.Ingest(ctx, patch, opts)
	if err != nil || !slices.Equal(res.Skipped, []space.Zone{31}) || resume.fills[31] != 0 || len(res.Snapshots) != 1 ||
		res.Chunks[space.UPSSouth] == 0 || res.Tag != tag || res.Tagged != res.Snapshots[space.UPSSouth] {
		t.Fatalf("resumed ingest %+v, fills %v, err %v", res, resume.fills, err)
	}
	second := res.Tagged
	var history []icechunk.SnapshotID
	for s, err := range db.Repository().Ancestry(ctx, icechunk.AtTag(tag)) {
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, s.ID)
		if s.ID == before {
			break
		}
	}
	if !slices.Equal(history, []icechunk.SnapshotID{second, first, before}) {
		t.Fatalf("expected one commit per zone: %v", history)
	}
	priorRequests := requests.Load()
	res, err = db.Ingest(ctx, patch, opts)
	if err != nil || !slices.Equal(res.Skipped, zones) || len(res.Snapshots) != 0 || res.Tagged != second || requests.Load() != priorRequests {
		t.Fatalf("repeat read or committed data: %+v, %v", res, err)
	}
	reader, err := db.Reader(ctx, icechunk.AtTag(tag))
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range zones {
		w := windowAt(t, z, 0.5, -80, 12)
		piece, err := reader.ReadWindow(ctx, "dem", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		g := w.Grid()
		var maxDiff float64
		for i, v := range piece.Float64s() {
			x, y := g.Centre(i/int(w.Cols), i%int(w.Cols))
			lon, lat, err := g.CRS.Inverse(x, y)
			if err != nil || math.IsNaN(v) {
				t.Fatalf("zone %s missing cell %d: %v, %g", z, i, err, v)
			}
			maxDiff = max(maxDiff, math.Abs(v-plane(lon, lat)))
		}
		if !(maxDiff <= 0.02) {
			t.Fatalf("zone %s maximum plane deviation %g m", z, maxDiff)
		}
		t.Logf("pinned mixed-band zone %s: %d cells, maximum difference %.6f m", z, w.Len(), maxDiff)
	}
	t.Logf("local HTTP reads: %d range requests, %d requested bytes; interrupted UTM fills %v, resumed UPS fills %v", requests.Load(), bytesRead.Load(), cut.fills, resume.fills)
	// A window with no catalog tile clears reused validity buffers.
	w := windowAt(t, space.UPSSouth, 3, -85, 4)
	values, valid := make([]float64, w.Len()+1), make([]bool, w.Len()+1)
	for i := range valid {
		valid[i] = true
	}
	if err := resume.Router.Fill(ctx, w, values, valid); err != nil || slices.Contains(valid[:w.Len()], true) || !valid[w.Len()] {
		t.Fatalf("missing source did not leave invalid cells: %v, %v", valid, err)
	}
	if err := resume.Router.Fill(ctx, space.Window{}, nil, nil); err != nil {
		t.Fatalf("empty window should be a no-op: %v", err)
	}
}
