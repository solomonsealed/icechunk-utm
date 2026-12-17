package consistency

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/solomonsealed/geozarr-go/cogsrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
	"github.com/solomonsealed/zarr-go/httpstore"
)

// Copernicus DEM tiles, read through cogsrc and source.Raster into a 25 m
// layer, match gdalwarp in both zones that hold the ground beside a strip edge:
// a tile of 1" cells in the Alps, and one at 70°N, where tiles are 1200 × 3600
// and cells 3" by 1". The test reads the crops of the tiles that
// consistency/record.py kept, written as the tiles are. With UTM_LIVE=1 it reads
// the tiles themselves over HTTPS.
func TestCopernicusAgainstGdalwarp(t *testing.T) {
	var fixture struct {
		URL   string
		Cases []struct {
			Key, Crop string
			Box       [4]float64
			Targets   []gdalWarp
		}
	}
	raw, err := os.ReadFile("testdata/copernicus.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	var st zarr.Store = zarr.NewLocalStore("testdata")
	live := os.Getenv("UTM_LIVE") != ""
	if live {
		if st, err = httpstore.New(fixture.URL, nil); err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range fixture.Cases {
		tile := strings.TrimSuffix(strings.TrimPrefix(c.Crop, "copernicus_"), ".tif")
		t.Run(tile, func(t *testing.T) {
			ctx := t.Context()
			key := c.Crop
			if live {
				key = c.Key
			}
			ds, err := cogsrc.Open(ctx, st, key, nil)
			if err != nil {
				t.Fatal(err)
			}
			// The tiles carry EPSG:4326 alone: EGM2008 is in the product's documentation.
			frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
			raster, err := source.NewRaster(ctx, ds, cogsrc.DataName, &source.RasterOptions{Frame: &frame})
			if err != nil {
				t.Fatal(err)
			}
			db, err := utmdb.Create(ctx, storage.NewMemory(nil), nil)
			if err != nil {
				t.Fatal(err)
			}
			layer := utmdb.Layer{Name: "dem", DataType: "float32", Units: "m", Native: space.M25, VerticalDatum: frame.Vertical}
			for _, target := range c.Targets {
				layer.Zones = append(layer.Zones, target.window(t).Zone)
			}
			if err := db.CreateLayer(ctx, layer); err != nil {
				t.Fatal(err)
			}
			box := space.Box{West: c.Box[0], South: c.Box[1], East: c.Box[2], North: c.Box[3]}
			res, err := db.Update(ctx, nil, utmdb.Patch{Layer: layer.Name, Source: clipped{raster, box}})
			if err != nil {
				t.Fatal(err)
			}
			reader, err := db.Reader(ctx, icechunk.AtBranch(db.Branch))
			if err != nil {
				t.Fatal(err)
			}

			// Where the tile's cells are narrower than the layer's, as 1" is
			// 21 m east to west at 46°N, Fill averages bilinear samples across
			// each cell, while gdalwarp widens its bilinear kernel. The two
			// then differ by more than rounding, though not on average: in the
			// Alps by 0.22 m at 25 m, where at 20 m, with neither, it's 0.002 m.
			// Tiles' cells are 1" north to south, wider than 25 m.
			sd := 0.05
			_, lat := box.Centre()
			if g := raster.Grid(); g.Transform[0]*math.Pi/180*space.ParallelRadius(lat) < layer.Native.Cell() {
				sd = 0.5
			}
			for _, target := range c.Targets {
				t.Run(target.Zone, func(t *testing.T) {
					w := target.window(t)
					if res.Chunks[w.Zone] == 0 {
						t.Fatal("the tile wrote no chunks to the zone")
					}
					target.check(t, reader, layer.Name, w, sd)
				})
			}
		})
	}
}
