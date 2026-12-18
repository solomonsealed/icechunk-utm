package consistency

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	copc "github.com/solomonsealed/copc-go"
	zarr "github.com/solomonsealed/zarr-go"
)

// TestPublic3DEPStripEdgeMatchesPDAL is an opt-in replay using a public tile
// and locally generated reference files. See public-3dep.md for the command.
func TestPublic3DEPStripEdgeMatchesPDAL(t *testing.T) {
	dir := os.Getenv("UTM_3DEP_DIR")
	if dir == "" {
		t.Skip("set UTM_3DEP_DIR to the pinned public 3DEP input and PDAL output directory")
	}
	for name, want := range map[string]string{
		"tile.copc.laz": "86f550c5acbec48d55a9fa8377c6bf16cf3ce914477b75772654c006ee90e1ed",
		"g2018u0.gtx":   "666d2c83f54960a0e35aa977cb7b27866d1d246c62a7d28ccda5d3ba0b574f2c",
		"egm08_25.gtx":  "5c3c7e49009141bf26dc1a9f3efd77f2a1b2c98d24b6c2bbf0a3425bd9169ea5",
	} {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.New()
		_, err = io.Copy(hash, f)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("hash %s: %v, close: %v", name, err, closeErr)
		}
		if got := fmt.Sprintf("%x", hash.Sum(nil)); got != want {
			t.Fatalf("%s hash %s, want %s", name, got, want)
		}
	}
	f, err := copc.Open(t.Context(), zarr.NewLocalStore(dir), "tile.copc.laz", nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := f.Header().PointCount; n != 4418657 {
		t.Fatalf("public tile has %d points, want 4418657", n)
	}
	reference := copcReference{PDAL: "PDAL 2.10.2", PROJ: "9.8.1", Zones: []copcZoneReference{
		{Zone: "17", X0: 763196, Y0: 4213962, Width: 192, Height: 192, Min: "zone17_min.bin", Count: "zone17_count.bin", HeightCells: 36603},
		{Zone: "18", X0: 236611, Y0: 4213962, Width: 192, Height: 192, Min: "zone18_min.bin", Count: "zone18_count.bin", HeightCells: 36621},
	}}
	checkCOPCUpdate(t, f, geoidsFrom(t, dir), dir, reference, 500)
}
