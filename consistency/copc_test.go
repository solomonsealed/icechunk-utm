package consistency

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	copc "github.com/solomonsealed/copc-go"
	"github.com/solomonsealed/copc-go/grid"
	"github.com/solomonsealed/copc-go/las"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/source/copcsrc"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

type copcReference struct {
	PDAL, PROJ string
	Zones      []copcZoneReference
}

type copcZoneReference struct {
	Zone          string
	X0, Y0        float64
	Width, Height uint64
	Min, Count    string
	// HeightCells is the exact populated-cell count, if known.
	HeightCells int
}

// TestCOPCUpdateMatchesPDAL replays readers.copc, the PROJ datum and geoid
// transformation, and writers.gdal on either side of the UTM 10|11 boundary.
func TestCOPCUpdateMatchesPDAL(t *testing.T) {
	var reference copcReference
	if err := json.Unmarshal(copcFixture(t, "testdata", "copc.json"), &reference); err != nil {
		t.Fatal(err)
	}
	f, err := copc.Open(t.Context(), zarr.NewLocalStore("testdata"), "copc_points.copc.laz", nil)
	if err != nil {
		t.Fatal(err)
	}
	checkCOPCUpdate(t, f, geoids(t), "testdata", reference, 250)
}

func checkCOPCUpdate(t *testing.T, f *copc.File, grids []source.Geoid, dir string, reference copcReference, chunk uint64) {
	t.Helper()
	ctx := t.Context()
	// The fixture declares generic NAD83 like 3DEP. Identify the realization
	// before shifting and keep the file's NAVD88 vertical datum.
	opts := copcsrc.Options{Frame: &space.Frame{Datum: nad83, Epoch: space.Epoch}, Geoids: grids}
	count, err := copcsrc.New(f, &copcsrc.Options{Stat: grid.Count, Frame: opts.Frame, Geoids: opts.Geoids})
	if err != nil {
		t.Fatal(err)
	}
	opts.Fields = las.Classification
	opts.Keep = func(p *las.Points, i int) bool { return p.Classification[i] == 2 }
	dem, err := copcsrc.New(f, &opts)
	if err != nil {
		t.Fatal(err)
	}
	if frame := dem.Frame(); frame.Datum != nad83 || frame.Vertical != navd88 || frame.Epoch != space.Epoch {
		t.Fatalf("source frame %+v", frame)
	}
	db, err := utmdb.Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	var zones []space.Zone
	for _, fixture := range reference.Zones {
		z, err := space.ParseZone(fixture.Zone)
		if err != nil {
			t.Fatal(err)
		}
		zones = append(zones, z)
	}
	if err := db.CreateLayer(ctx, utmdb.Layer{
		Name: "dem", DataType: "float32", Units: "m", Native: space.M1, VerticalDatum: egm2008,
		Zones: zones, SpatialChunk: chunk,
		Extra: []utmdb.Variable{{Name: "count", DataType: "uint16", Fill: uint16(0), Aggregate: utmdb.Sum}},
	}); err != nil {
		t.Fatal(err)
	}
	// An unsupported datum cannot write to the shifted layer.
	unsupportedOpts := opts
	unsupportedOpts.Frame = &space.Frame{Datum: "NAD83 (1986)"}
	unsupported, err := copcsrc.New(f, &unsupportedOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Update(ctx, nil, utmdb.Patch{Layer: "dem", Source: unsupported}); !errors.Is(err, utmdb.ErrFrame) {
		t.Fatalf("unsupported source datum: %v, want ErrFrame", err)
	}
	result, err := db.Update(ctx, &utmdb.UpdateOptions{Concurrency: 2, MaxChunks: 100},
		utmdb.Patch{Layer: "dem", Source: dem}, utmdb.Patch{Layer: "dem", Variable: "count", Source: count})
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(ctx, icechunk.AtSnapshot(result.Snapshot))
	if err != nil {
		t.Fatal(err)
	}
	// The commit preserves the original frames of both the dem and count,
	// even though the values in the chunk have already been shifted.
	wantFrame := map[string]any{"datum": nad83, "epoch": float64(space.Epoch), "vertical": navd88}
	wantFrames := []map[string]any{wantFrame, wantFrame}
	next, stop := iter.Pull2(r.Ancestry(ctx))
	snapshot, err, ok := next()
	stop()
	if err != nil || !ok || snapshot.ID != result.Snapshot {
		t.Fatalf("first ancestor %v (%v), want %v", snapshot.ID, err, result.Snapshot)
	}
	encoded, err := json.Marshal(snapshot.Metadata["utm:frame"])
	if err != nil {
		t.Fatal(err)
	}
	var frames []map[string]any
	if err := json.Unmarshal(encoded, &frames); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(frames, wantFrames) {
		t.Fatalf("metadata frames %s, want %v", encoded, wantFrames)
	}
	for _, fixture := range reference.Zones {
		z, err := space.ParseZone(fixture.Zone)
		if err != nil {
			t.Fatal(err)
		}
		layout := space.Layout{Zone: z, Level: space.M1}
		row, col, ok := layout.CellOf(fixture.X0+0.5, fixture.Y0+float64(fixture.Height)-0.5)
		if !ok || layout.XEdge(col) != fixture.X0 || layout.YEdge(row) != fixture.Y0+float64(fixture.Height) {
			t.Fatalf("zone %s: fixture does not align with the zone lattice", z)
		}
		w := space.Window{Zone: z, Level: space.M1, Row: row, Col: col, Rows: fixture.Height, Cols: fixture.Width}
		min, err := r.ReadWindow(ctx, "dem", w, nil)
		if err != nil {
			t.Fatal(err)
		}
		counts, err := r.ReadWindow(ctx, "dem", w, &utmdb.ReadOptions{Variable: "count"})
		if err != nil {
			t.Fatal(err)
		}
		wantMin, wantCount := copcFixture(t, dir, fixture.Min), copcFixture(t, dir, fixture.Count)
		minima, numbers := min.Float64s(), counts.Float64s()
		if len(wantMin) != len(minima)*8 || len(wantCount) != len(numbers)*2 {
			t.Fatalf("zone %s: wrong reference dimensions", z)
		}
		var checked int
		var worst float64
		for i, got := range minima {
			want := math.Float64frombits(binary.LittleEndian.Uint64(wantMin[i*8:]))
			if math.IsNaN(got) != math.IsNaN(want) {
				t.Fatalf("zone %s cell %d: height %v, PDAL %v", z, i, got, want)
			}
			if !math.IsNaN(want) {
				worst = math.Max(worst, math.Abs(got-want))
				checked++
			}
			n := float64(binary.LittleEndian.Uint16(wantCount[i*2:]))
			if c := numbers[i]; c != n && !(n == 0 && math.IsNaN(c)) {
				t.Fatalf("zone %s cell %d: count %v, PDAL %v", z, i, c, n)
			}
		}
		if checked < 2000 || worst > 0.0001 || (fixture.HeightCells != 0 && checked != fixture.HeightCells) {
			t.Errorf("zone %s: %d height cells, maximum PDAL difference %.6g m", z, checked, worst)
		}
		t.Logf("zone %s: %d height cells within %.6g m of %s using a pipeline selected by PROJ %s, counts exact", z, checked, worst, reference.PDAL, reference.PROJ)
	}
}

func copcFixture(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
