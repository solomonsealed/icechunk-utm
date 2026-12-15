package utmdb

import (
	"math"
	"testing"

	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

// BenchmarkPatch is the update path's cost: a patch of about 1 km² inside a full
// chunk, read, merged, encoded and committed, with objects in memory.
func BenchmarkPatch(b *testing.B) {
	db, err := Create(ctx, storage.NewMemory(nil), nil)
	if err != nil {
		b.Fatal(err)
	}
	if err := db.CreateLayer(ctx, elevation); err != nil {
		b.Fatal(err)
	}
	terrain := func(lon, lat float64) (float64, bool) {
		return 800 + 400*math.Sin(lon*40)*math.Cos(lat*50) + 120*math.Sin(lon*310+lat*270) + 25*math.Sin(lon*2300)*math.Sin(lat*2100), true
	}
	whole := space.Box{West: 15, South: 47, East: 15.2, North: 47.2}
	if _, err := db.Update(ctx, &UpdateOptions{Concurrency: 8}, Patch{Layer: "surface", Source: source.Func{Box: whole, At: terrain}}); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := range b.N {
		lon := 15.05 + float64(i%8)*0.01
		box := space.Box{West: lon, South: 47.05, East: lon + 0.013, North: 47.059}
		if _, err := db.Update(ctx, nil, Patch{Layer: "surface", Source: source.Func{Box: box, At: terrain}}); err != nil {
			b.Fatal(err)
		}
	}
}
