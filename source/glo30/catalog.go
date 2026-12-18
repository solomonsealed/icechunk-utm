// Package glo30 routes 25 m output windows to the required COG tiles in a
// locked public Copernicus GLO-30 catalog. Routing uses only metadata;
// the selected rasters are opened lazily with identity-pinned range reads.
package glo30

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/space"
)

// PublicEndpoint is the HTTPS endpoint for the public GLO-30 COG inventory.
const PublicEndpoint = "https://" + glo30catalog.Bucket + ".s3.amazonaws.com"

// Tile is the immutable object identity and nominal one-degree southwest
// corner recorded in the catalog.
type Tile struct {
	Key, ETag string
	Size      int64
	Lat, Lon  int
}

// Catalog is a validated, key-sorted inventory. Keep the original JSONL and
// its SHA-256 as part of the ingest lock. The fields are private so callers
// cannot change tile identities after validation.
type Catalog struct {
	tiles []Tile
	sha   string
	bytes uint64
}

// ReadCatalog reads the planner's JSONL format and requires the exact file
// SHA-256 from the execution plan. It reads no TIFF bodies.
func ReadCatalog(r io.Reader, expectedSHA256 string) (*Catalog, error) {
	if hash, err := hex.DecodeString(expectedSHA256); err != nil || len(hash) != sha256.Size {
		return nil, fmt.Errorf("glo30: expected a catalog SHA-256")
	}
	c, err := glo30catalog.Read(r)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(c.SHA256, expectedSHA256) {
		return nil, fmt.Errorf("glo30: catalog SHA-256 %s, want %s", c.SHA256, expectedSHA256)
	}
	out := &Catalog{sha: c.SHA256, bytes: c.Bytes, tiles: make([]Tile, len(c.Tiles))}
	for i, t := range c.Tiles {
		out.tiles[i] = Tile{Key: t.Key, ETag: t.ETag, Size: int64(t.Size), Lat: *t.Lat, Lon: *t.Lon}
	}
	return out, nil
}

// SHA256 returns the hash of the exact catalog bytes.
func (c *Catalog) SHA256() string { return c.sha }

// Len returns the number of catalog tiles.
func (c *Catalog) Len() int { return len(c.tiles) }

// SourceBytes returns the sum of the catalog object sizes, independently of
// how many bytes a particular COG range read needs.
func (c *Catalog) SourceBytes() uint64 { return c.bytes }

const (
	// The public source has a one-arcsecond latitude lattice; longitude
	// spacing reaches ten arcseconds at the poles. The conservative halo
	// includes both bilinear neighbors even across a latitude-band change,
	// with a small allowance for metadata/projection roundoff. Output-cell
	// footprints are accounted for by space.Cover's cell rounding.
	latHalo = 1.0/3600 + 1e-6
	lonHalo = 10.0/3600 + 1e-6
)

func (t Tile) footprint() space.Box {
	west, east := float64(t.Lon)-lonHalo, float64(t.Lon+1)+lonHalo
	if west < -180 {
		west += 360
	}
	if east > 180 {
		east -= 360
	}
	return space.Box{
		West: west, East: east,
		South: max(-90, float64(t.Lat)-latHalo), North: min(90, float64(t.Lat+1)+latHalo),
	}
}

// The public S3 COG conversion removed redundant east and south posts.
// Consequently rows are 3600, and longitude width varies by latitude band.
// Use the tile's midpoint to choose the band for both hemispheres.
// See https://copernicus-dem-30m.s3.amazonaws.com/readme.html.
func (t Tile) columns() int {
	lat := float64(t.Lat) + 0.5
	if lat < 0 {
		lat = -lat
	}
	switch {
	case lat < 50:
		return 3600
	case lat < 60:
		return 2400
	case lat < 70:
		return 1800
	case lat < 80:
		return 1200
	case lat < 85:
		return 720
	default:
		return 360
	}
}
