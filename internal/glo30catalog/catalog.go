// Package glo30catalog reads the locked metadata inventory used by the GLO-30 planner and remote tile router.
package glo30catalog

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/solomonsealed/icechunk-utm/space"
)

const Bucket = "copernicus-dem-30m"

// The public GLO-30 bucket contains one COG per one-degree tile. The key
// encodes the nominal southwest corner, with signed degrees.
var tileStem = regexp.MustCompile(`^Copernicus_DSM_COG_10_([NS])([0-9]{2})_00_([EW])([0-9]{3})_00_DEM$`)

type Tile struct {
	Key      string `json:"key"`
	Size     uint64 `json:"size"`
	ETag     string `json:"etag"`
	Modified string `json:"modified"`
	Lat      *int   `json:"lat"`
	Lon      *int   `json:"lon"`
}

func (t Tile) Box() space.Box {
	lat, lon := float64(*t.Lat), float64(*t.Lon)
	return space.Box{West: lon, South: lat, East: lon + 1, North: lat + 1}
}

func tileCoords(key string) (lat, lon int, err error) {
	stem, file, ok := strings.Cut(key, "/")
	match := tileStem.FindStringSubmatch(stem)
	if !ok || file != stem+".tif" || match == nil {
		return 0, 0, fmt.Errorf("invalid GLO-30 tile key %q", key)
	}
	lat, _ = strconv.Atoi(match[2])
	lon, _ = strconv.Atoi(match[4])
	// Zero has canonical north/east spelling, and the tile's southwest
	// point must be inside [-90,90) and [-180,180).
	if match[1] == "S" {
		if lat == 0 {
			return 0, 0, fmt.Errorf("noncanonical latitude in %q", key)
		}
		lat = -lat
	}
	if match[3] == "W" {
		if lon == 0 {
			return 0, 0, fmt.Errorf("noncanonical longitude in %q", key)
		}
		lon = -lon
	}
	if lat < -90 || lat >= 90 || lon < -180 || lon >= 180 {
		return 0, 0, fmt.Errorf("tile outside geographic lattice: %q", key)
	}
	return lat, lon, nil
}

// The catalog must identify one strong HTTP entity tag. Bare wildcard,
// weak, missing, or control-character-containing values cannot pin an object.
func validETag(tag string) bool {
	if len(tag) >= 2 && tag[0] == '"' && tag[len(tag)-1] == '"' {
		tag = tag[1 : len(tag)-1]
	} else if tag == "*" {
		return false
	}
	if tag == "" {
		return false
	}
	for i := range len(tag) {
		if tag[i] <= ' ' || tag[i] == '"' || tag[i] == 0x7f {
			return false
		}
	}
	return true
}

type Catalog struct {
	Tiles  []Tile
	Bytes  uint64
	SHA256 string
}

// Read hashes the exact manifest bytes and requires a unique,
// key-sorted inventory. ETags are opaque object identifiers, not MD5 promises.
func Read(r io.Reader) (Catalog, error) {
	var out Catalog
	hash := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(r, hash))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var previous string
	for line := 1; scanner.Scan(); line++ {
		dec := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
		dec.DisallowUnknownFields()
		var t Tile
		if err := dec.Decode(&t); err != nil {
			return Catalog{}, fmt.Errorf("catalog line %d: %w", line, err)
		}
		if err := dec.Decode(new(any)); err != io.EOF {
			return Catalog{}, fmt.Errorf("catalog line %d: trailing JSON", line)
		}
		lat, lon, err := tileCoords(t.Key)
		if err != nil {
			return Catalog{}, fmt.Errorf("catalog line %d: %w", line, err)
		}
		if t.Lat == nil || t.Lon == nil || *t.Lat != lat || *t.Lon != lon {
			return Catalog{}, fmt.Errorf("catalog line %d: coordinates disagree with %q", line, t.Key)
		}
		if t.Key <= previous {
			return Catalog{}, fmt.Errorf("catalog line %d: duplicate or unsorted key %q", line, t.Key)
		}
		if t.Size == 0 || t.Size > math.MaxInt64 || t.Size > math.MaxUint64-out.Bytes || !validETag(t.ETag) {
			return Catalog{}, fmt.Errorf("catalog line %d: missing or invalid object metadata", line)
		}
		if _, err := time.Parse(time.RFC3339Nano, t.Modified); err != nil {
			return Catalog{}, fmt.Errorf("catalog line %d: invalid modification time: %w", line, err)
		}
		out.Tiles = append(out.Tiles, t)
		out.Bytes += t.Size
		previous = t.Key
	}
	if err := scanner.Err(); err != nil {
		return Catalog{}, err
	}
	if len(out.Tiles) == 0 {
		return Catalog{}, fmt.Errorf("catalog is empty")
	}
	out.SHA256 = fmt.Sprintf("%x", hash.Sum(nil))
	return out, nil
}
