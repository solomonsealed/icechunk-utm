package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/internal/glo30catalog"
	"github.com/solomonsealed/icechunk-utm/space"
)

func fixtureTile(lat, lon int) glo30catalog.Tile {
	ns, ew := "N", "E"
	if lat < 0 {
		ns = "S"
	}
	if lon < 0 {
		ew = "W"
	}
	stem := fmt.Sprintf("Copernicus_DSM_COG_10_%s%02d_00_%s%03d_00_DEM", ns, max(lat, -lat), ew, max(lon, -lon))
	return glo30catalog.Tile{Key: stem + "/" + stem + ".tif", Size: 12345, ETag: `"opaque-etag"`, Modified: "2021-04-21T14:06:51.000Z", Lat: &lat, Lon: &lon}
}

func catalogJSON(t *testing.T, tiles ...glo30catalog.Tile) string {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, v := range tiles {
		if err := enc.Encode(v); err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

func TestCatalog(t *testing.T) {
	a, b := fixtureTile(0, 0), fixtureTile(0, 1)
	raw := catalogJSON(t, a, b)
	c, err := glo30catalog.Read(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Tiles) != 2 || c.Bytes != 24690 || c.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) {
		t.Fatalf("wrong catalog summary %+v", c)
	}
	t.Run("refusals", func(t *testing.T) {
		bad := a
		bad.Lat = nil
		missing := catalogJSON(t, bad)
		bad = a
		lat := 1
		bad.Lat = &lat
		mismatched := catalogJSON(t, bad)
		bad = a
		bad.Key = strings.Replace(bad.Key, "N00", "S00", 2)
		noncanonical := catalogJSON(t, bad)
		bad = a
		bad.Key = strings.Replace(bad.Key, ".tif", ".xml", 1)
		wrongKey := catalogJSON(t, bad)
		bad = a
		bad.ETag = `""`
		badTag := catalogJSON(t, bad)
		bad.ETag = "*"
		wildcard := catalogJSON(t, bad)
		bad.ETag = `W/"opaque"`
		weak := catalogJSON(t, bad)
		bad.ETag = "bad\x7f"
		control := catalogJSON(t, bad)
		bad = a
		bad.Modified = "yesterday"
		badModified := catalogJSON(t, bad)
		bad = a
		bad.Size = 0
		badSize := catalogJSON(t, bad)
		bad.Size = uint64(1) << 63
		tooLarge := catalogJSON(t, bad)
		for name, input := range map[string]string{
			"empty": "", "duplicate": catalogJSON(t, a, a), "unsorted": catalogJSON(t, b, a),
			"missing coordinate": missing, "mismatch": mismatched, "noncanonical": noncanonical, "wrong key": wrongKey,
			"bad etag": badTag, "wildcard etag": wildcard, "weak etag": weak, "control in etag": control,
			"bad modified": badModified, "zero size": badSize, "oversized tile": tooLarge,
			"bad latitude":  catalogJSON(t, fixtureTile(90, 0)),
			"bad longitude": catalogJSON(t, fixtureTile(0, 180)),
			"trailing JSON": strings.TrimSpace(catalogJSON(t, a)) + " {}\n",
			"unknown field": strings.Replace(raw, `"size":`, `"unexpected":42,"size":`, 1),
		} {
			t.Run(name, func(t *testing.T) {
				if _, err := glo30catalog.Read(strings.NewReader(input)); err == nil {
					t.Fatal("invalid catalog accepted")
				}
			})
		}
	})
}

type coord struct{ row, col uint64 }
type naive map[coord]bool

func (s naive) parents(f uint64) naive {
	p := naive{}
	for c := range s {
		p[coord{c.row / f, c.col / f}] = true
	}
	return p
}

func TestGeometry(t *testing.T) {
	tiles := []glo30catalog.Tile{fixtureTile(-81, -180), fixtureTile(0, 5), fixtureTile(0, 6), fixtureTile(0, 179), fixtureTile(84, 0)}
	slices.SortFunc(tiles, func(a, b glo30catalog.Tile) int { return strings.Compare(a.Key, b.Key) })
	c, err := glo30catalog.Read(strings.NewReader(catalogJSON(t, tiles...)))
	if err != nil {
		t.Fatal(err)
	}
	r, err := estimate(c, []uint64{1000, 250})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.ZoneSources) != 62 || r.ZoneSources[int(space.UPSNorth)-1].Tiles == 0 ||
		r.ZoneSources[int(space.UPSSouth)-1].Tiles == 0 || r.ZoneSources[0].Tiles == 0 || r.ZoneSources[59].Tiles == 0 {
		t.Fatal("polar or antimeridian coverage lost")
	}
	if r.SourceBytesByZoneSum <= r.SourceBytes {
		t.Fatal("overlapping zones not counted")
	}
	var overlap uint64
	for _, l := range r.Layouts {
		if l.FullChunkBytes != l.ChunkCells*l.ChunkCells*4 {
			t.Fatal("wrong full chunk size")
		}
		for _, zr := range l.Zones {
			z, err := space.ParseZone(zr.Zone)
			if err != nil {
				t.Fatal(err)
			}
			cs, ps := naive{}, naive{}
			for _, tile := range tiles {
				for _, w := range space.Cover(tile.Box(), native) {
					if w.Zone == z {
						for cw := range w.Chunks(l.ChunkCells) {
							cs[coord{cw.Row / l.ChunkCells, cw.Col / l.ChunkCells}] = true
						}
					}
				}
				for _, w := range space.Primary(tile.Box(), native) {
					if w.Zone == z {
						for cw := range w.Chunks(l.ChunkCells) {
							ps[coord{cw.Row / l.ChunkCells, cw.Col / l.ChunkCells}] = true
						}
					}
				}
			}
			level := native
			for i, stats := range zr.Levels {
				if i > 0 {
					p, f, ok := level.Parent()
					if !ok {
						t.Fatal("extra overview")
					}
					cs, ps = cs.parents(uint64(f)), ps.parents(uint64(f))
					level = p
				}
				var outside uint64
				for coord := range cs {
					if !ps[coord] {
						outside++
					}
				}
				rows, cols := (space.Layout{Zone: z, Level: level}).Shape()
				if stats.GridChunkPositions != divideUp(rows, l.ChunkCells)*divideUp(cols, l.ChunkCells) ||
					stats.CandidateChunks > stats.GridChunkPositions ||
					stats.Level != level.String() || stats.CandidateChunks != uint64(len(cs)) ||
					stats.PrimaryChunks != uint64(len(ps)) || stats.OverlapOnlyChunks != outside ||
					stats.ManifestPartitions != uint64(len(cs.parents(manifestSide))) ||
					stats.RawFullChunkBytes != uint64(len(cs))*l.FullChunkBytes {
					t.Fatalf("zone %s level %s: unexpected stats %+v", z, level, stats)
				}
				overlap += outside
			}
		}
	}
	if overlap == 0 {
		t.Fatal("overlap did not add candidates")
	}
}

func TestChunkDedupAndSplit(t *testing.T) {
	// Match the default split used by real repository creation.
	rules := utmdb.DefaultSplitting()
	if len(rules) != 1 || len(rules[0].Dims) != 2 || rules[0].Dims[0].NumChunks != manifestSide || rules[0].Dims[1].NumChunks != manifestSide {
		t.Fatal("planner split no longer matches UTM default")
	}
	s := forLayout(1, native, 250)
	w := space.Window{Zone: 1, Level: native, Row: 63 * 250, Col: 63 * 250, Rows: 500, Cols: 500}
	s.add(w, 250)
	s.add(w, 250)
	if n := s.count(); n != 4 {
		t.Fatalf("dedup contains %d chunks", n)
	}
	if n := s.manifests(); n != 4 {
		t.Fatalf("expected four split partitions, got %d", n)
	}
}

func TestCommandDeterministic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.jsonl")
	raw := catalogJSON(t, fixtureTile(0, 6))
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var a, b bytes.Buffer
	args := []string{"-catalog", path, "-sha256", fmt.Sprintf("%x", sha256.Sum256([]byte(raw))), "-chunks", "1000,250"}
	for _, out := range []*bytes.Buffer{&a, &b} {
		if err := run(args, out, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("report changed between identical inputs")
	}
	args[3] = strings.Repeat("0", 64)
	if err := run(args, new(bytes.Buffer), io.Discard); err == nil {
		t.Fatal("wrong digest accepted")
	}
}
