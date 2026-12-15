package utmdb_test

import (
	"context"
	"fmt"
	"math"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// A patch across the edge between zones 32 and 33, in one commit.
func Example() {
	ctx := context.Background()
	db, err := utmdb.Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		panic(err)
	}
	err = db.CreateLayer(ctx, utmdb.Layer{
		Name: "elevation", DataType: "int32", Fill: int32(math.MinInt32), ScaleFactor: 0.01,
		Units: "m", Native: space.M25,
	})
	if err != nil {
		panic(err)
	}
	box := space.Box{West: 11.99, South: 60, East: 12.01, North: 60.01}
	src := source.Func{Box: box, At: func(lon, lat float64) (float64, bool) { return 100, true }}
	res, err := db.Update(ctx, nil, utmdb.Patch{Layer: "elevation", Source: src})
	if err != nil {
		panic(err)
	}
	fmt.Println("chunks written in zones 32 and 33:", res.Chunks[32], res.Chunks[33])

	if _, err := db.RebuildOverviews(ctx, "elevation", nil); err != nil {
		panic(err)
	}
	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
	if err != nil {
		panic(err)
	}
	// This box is under 10 km across, so one zone answers for all of it.
	pieces, err := r.Read(ctx, "elevation", box, space.M25, nil)
	if err != nil {
		panic(err)
	}
	p := pieces[0]
	fmt.Println("pieces:", len(pieces), "from zone", p.Window.Zone)
	for _, v := range p.Float64s() {
		if !math.IsNaN(v) {
			fmt.Println("a cell holds", v)
			break
		}
	}
	// Output:
	// chunks written in zones 32 and 33: 1 1
	// pieces: 1 from zone 33
	// a cell holds 100
}
