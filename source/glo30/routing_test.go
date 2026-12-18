package glo30

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/space"
)

func testRecord(lat, lon int) glo30catalog.Tile {
	ns, ew := "N", "E"
	if lat < 0 {
		ns = "S"
	}
	if lon < 0 {
		ew = "W"
	}
	stem := fmt.Sprintf("Copernicus_DSM_COG_10_%s%02d_00_%s%03d_00_DEM", ns, max(lat, -lat), ew, max(lon, -lon))
	return glo30catalog.Tile{Key: stem + "/" + stem + ".tif", ETag: "catalog-tag", Size: 100000,
		Modified: "2022-05-09T14:46:35.000Z", Lat: &lat, Lon: &lon}
}

func testCatalog(t *testing.T, records ...glo30catalog.Tile) *Catalog {
	t.Helper()
	slices.SortFunc(records, func(a, b glo30catalog.Tile) int { return strings.Compare(a.Key, b.Key) })
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, record := range records {
		if err := enc.Encode(record); err != nil {
			t.Fatal(err)
		}
	}
	sha := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
	if _, err := ReadCatalog(bytes.NewReader(buf.Bytes()), strings.Repeat("0", 64)); err == nil {
		t.Fatal("wrong catalog digest was accepted")
	}
	c, err := ReadCatalog(bytes.NewReader(buf.Bytes()), sha)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func windowAt(t *testing.T, z space.Zone, lon, lat float64, side uint64) space.Window {
	t.Helper()
	x, y, err := z.CRS().Forward(lon, lat)
	if err != nil {
		t.Fatal(err)
	}
	layout := space.Layout{Zone: z, Level: space.M25}
	row, col, ok := layout.CellOf(x, y)
	if !ok || row < side/2 || col < side/2 {
		t.Fatalf("point %g,%g outside %s", lon, lat, z)
	}
	return space.Window{Zone: z, Level: space.M25, Row: row - side/2, Col: col - side/2, Rows: side, Cols: side}
}

type tileCoord struct{ lat, lon int }

func coords(tiles []Tile) []tileCoord {
	out := make([]tileCoord, len(tiles))
	for i, t := range tiles {
		out[i] = tileCoord{t.Lat, t.Lon}
	}
	return out
}

func TestRoutingGeometry(t *testing.T) {
	c := testCatalog(t,
		testRecord(69, 23), testRecord(70, 23), testRecord(69, 24), testRecord(70, 24),
		testRecord(70, 25), testRecord(0, 179), testRecord(0, -180), testRecord(-90, -150),
		testRecord(-90, 0), testRecord(-90, 150), testRecord(-89, 0), testRecord(83, -180), testRecord(84, 179))
	// Geometry and sparse coverage are entirely independent of the client.
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("metadata-only operation caused network I/O")
		return nil, nil
	})}
	r, err := NewRouter(t.Context(), c, &Options{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	boxes, err := r.CoverageAt(t.Context(), space.M25)
	if err != nil || len(boxes) != c.Len() || c.SourceBytes() != 100000*uint64(c.Len()) {
		t.Fatalf("unexpected coverage/count: %v, %d, %d", err, len(boxes), c.SourceBytes())
	}
	boxes[0] = space.Box{}
	clean, _ := r.CoverageAt(t.Context(), space.M25)
	if clean[0] == (space.Box{}) {
		t.Fatal("caller changed immutable coverage")
	}
	for _, tc := range []struct {
		name string
		w    space.Window
		want []tileCoord
	}{
		{"latitude and zone seam", windowAt(t, 34, 24, 70, 2), []tileCoord{{69, 23}, {69, 24}, {70, 23}, {70, 24}}},
		{"same seam other zone", windowAt(t, 35, 24, 70, 2), []tileCoord{{69, 23}, {69, 24}, {70, 23}, {70, 24}}},
		{"east antimeridian", windowAt(t, 60, 180, 0.5, 2), []tileCoord{{0, 179}, {0, -180}}},
		{"west antimeridian", windowAt(t, 1, -180, 0.5, 2), []tileCoord{{0, 179}, {0, -180}}},
		{"south pole", windowAt(t, space.UPSSouth, 0, -90, 2), []tileCoord{{-90, 0}, {-90, 150}, {-90, -150}}},
		{"north cap and antimeridian", windowAt(t, space.UPSNorth, 180, 84, 2), []tileCoord{{83, -180}, {84, 179}}},
		{"absent", windowAt(t, 30, -3, 15, 1000), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.Tiles(tc.w)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(coords(got), tc.want) {
				t.Fatalf("got %+v, want %+v", coords(got), tc.want)
			}
			// Independently walk the sparse planner's footprints for this
			// window, and ensure indexed lookup returns the union exactly.
			var expected []Tile
			for i, b := range clean {
				for _, w := range space.Cover(b, space.M25) {
					if w.Zone == tc.w.Zone && intersects(w, tc.w) {
						expected = append(expected, c.tiles[i])
					}
				}
			}
			if tc.w.Zone.IsUTM() && !slices.Equal(got, expected) {
				t.Fatalf("index does not match sparse plan: %v, %v", got, expected)
			}
			for _, tile := range got {
				if !slices.Contains(expected, tile) {
					t.Fatalf("index returned tile outside sparse plan: %q", tile.Key)
				}
			}
		})
	}
	w := windowAt(t, 34, 24, 70, 2)
	limited, err := NewRouter(t.Context(), c, &Options{Client: client, MaxTilesPerWindow: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := limited.WithWindow(t.Context(), w, func([]TileRaster) error {
		t.Fatal("over-cap window invoked the visitor")
		return nil
	}); err == nil {
		t.Fatal("over-cap window accepted")
	}
	for _, w := range []space.Window{{}, {Zone: 63, Level: space.M25, Rows: 1, Cols: 1},
		{Zone: 1, Level: space.M100, Rows: 1, Cols: 1}, {Zone: 1, Level: space.M25, Rows: 1001, Cols: 1},
		{Zone: 1, Level: space.M25, Row: ^uint64(0), Rows: 1, Cols: 1}} {
		if _, err := r.Tiles(w); err == nil {
			t.Fatalf("invalid window accepted: %+v", w)
		}
	}
	if _, err := r.CoverageAt(t.Context(), space.M100); err == nil {
		t.Fatal("non-native coverage accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewRouter(ctx, c, nil); err == nil {
		t.Fatal("cancelled catalog indexing succeeded")
	}
}

func TestPolarRing(t *testing.T) {
	var records []glo30catalog.Tile
	for lon := -180; lon < 180; lon++ {
		records = append(records, testRecord(-90, lon))
	}
	c := testCatalog(t, records...)
	r, err := NewRouter(t.Context(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A small interior window must not open the neighboring wedges whose
	// projected bounding rectangles happen to reach this point.
	w := windowAt(t, space.UPSSouth, 0.5, -89.5, 1)
	got, err := r.Tiles(w)
	if err != nil || !slices.Equal(coords(got), []tileCoord{{-90, 0}}) {
		t.Fatalf("interior polar window got %v, %v", coords(got), err)
	}
	// At the pole every longitude is in the conservative window footprint.
	w = windowAt(t, space.UPSSouth, 0, -90, 2)
	got, err = r.Tiles(w)
	if err != nil || len(got) != 360 {
		t.Fatalf("whole-pole window got %d tiles, %v", len(got), err)
	}
	// Sample the actual projected footprint independently of the routing
	// bounds, including points on the edges. Every halo containing one of
	// these points must occur in the selected tile set, even at the seam.
	for _, sample := range []struct {
		lon, lat float64
		side     uint64
	}{
		{179.9999, -89.75, 250}, {-179.9999, -89.5, 1000},
		{50, -89.01, 250}, {-110, -89.9, 1000}, {0, -89.9999, 2},
	} {
		w := windowAt(t, space.UPSSouth, sample.lon, sample.lat, sample.side)
		got, err := r.Tiles(w)
		if err != nil {
			t.Fatal(err)
		}
		l := w.Layout()
		for y := range 5 {
			for x := range 5 {
				px := l.XEdge(w.Col) + float64(x)*float64(w.Cols)*25/4
				py := l.YEdge(w.Row) - float64(y)*float64(w.Rows)*25/4
				lon, lat, err := w.Zone.CRS().Inverse(px, py)
				if err != nil {
					t.Fatal(err)
				}
				point := space.Box{West: lon, East: lon, South: lat, North: lat}
				for i, b := range r.geometry.boxes {
					if boxesIntersect(point, b) && !slices.Contains(got, c.tiles[i]) {
						t.Fatalf("polar routing missed tile %q at %g,%g in %+v", c.tiles[i].Key, lon, lat, w)
					}
				}
			}
		}
	}
}

func TestGridContract(t *testing.T) {
	for _, lat := range []int{0, 49, 50, -51, 59, 60, -61, 70, -71, 80, -81, 85, -86, -90} {
		tile := Tile{Lat: lat, Lon: -180}
		dx, dy := 1/float64(tile.columns()), 1.0/3600
		g := space.Grid{CRS: space.LonLatCRS(), Rows: 3600, Cols: tile.columns()}
		g.Transform = [6]float64{dx, 0, -180 - dx/2, 0, -dy, float64(lat+1) + dy/2}
		if err := validateGrid(tile, g); err != nil {
			t.Fatal(err)
		}
		g.Transform[2] += dx / 2
		if err := validateGrid(tile, g); err == nil {
			t.Fatal("half-post registration shift accepted")
		}
	}
}
