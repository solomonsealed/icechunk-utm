package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"slices"
	"strings"

	"github.com/solomonsealed/geozarr-go/cogsrc"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
	zarr "github.com/solomonsealed/zarr-go"
)

// LockedCOG identifies a local DEM tile by its exact bytes. Key is a relative
// slash-separated path below the input directory. Include this inventory and
// the sampling and output settings in the caller's Ingest lock.
type LockedCOG struct {
	Key    string `json:"key"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// COGMosaic is a bounded, local proof of a multi-tile elevation source. It
// treats aligned EPSG:4326 single-band tiles with equal spatial sample spacing
// as one raster, so the sampler can fetch the posts on both sides of a seam.
// The input must contain heights in metres above EGM2008. Gaps are no-data; overlapping valid posts
// must agree. It accepts anisotropic spacing, such as 3 arcseconds longitude
// by 1 arcsecond latitude, within one common lattice.
//
// OpenLocalCOGMosaic verifies each input and retains only the verified bytes in
// memory. This is suitable for a small rehearsal or local mosaic, while a
// catalog-wide reader needs bounded caching and identity-checked range reads.
type COGMosaic struct {
	grid  space.Grid
	tiles []mosaicTile
}

type mosaicTile struct {
	key      string
	raster   *Raster
	row, col int
}

// Bound the rectangular virtual lattice even if the individual files contain
// few bytes, and the number of source cells read by one Fill.
const maxMosaicCells = 1 << 26
const maxMosaicReadCells = 1 << 22

// OpenLocalCOGMosaic opens an explicitly byte-capped inventory of local DEM
// files. A missing, changed, duplicate or malformed input is an error before
// a source is returned. The input directory is opened as a root so relative
// names cannot escape it. Snapshotted bytes are immutable for later fills.
func OpenLocalCOGMosaic(ctx context.Context, dir string, assets []LockedCOG, maxBytes int64) (*COGMosaic, error) {
	if len(assets) == 0 || maxBytes <= 0 {
		return nil, fmt.Errorf("source: COG mosaic needs an inventory and positive byte cap")
	}
	assets = slices.Clone(assets)
	slices.SortFunc(assets, func(a, b LockedCOG) int { return strings.Compare(a.Key, b.Key) })
	remaining := maxBytes
	var previous string
	for _, a := range assets {
		if !fs.ValidPath(a.Key) || a.Key == "." || strings.Contains(a.Key, "\\") || a.Key == previous || a.Size <= 0 || a.Size == math.MaxInt64 {
			return nil, fmt.Errorf("source: invalid or duplicate locked COG %q", a.Key)
		}
		if hash, err := hex.DecodeString(a.SHA256); err != nil || len(hash) != sha256.Size {
			return nil, fmt.Errorf("source: invalid SHA-256 for %q", a.Key)
		}
		if a.Size > remaining {
			return nil, fmt.Errorf("source: COG mosaic exceeds %d input bytes", maxBytes)
		}
		remaining -= a.Size
		previous = a.Key
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var tiles []mosaicTile
	frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
	store := zarr.NewMemoryStore()
	for _, a := range assets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := readLockedCOG(root, a)
		if err != nil {
			return nil, err
		}
		if err := store.Set(ctx, a.Key, data); err != nil {
			return nil, err
		}
		ds, err := cogsrc.Open(ctx, store, a.Key, nil)
		if err != nil {
			return nil, fmt.Errorf("source: open %q: %w", a.Key, err)
		}
		r, err := NewRaster(ctx, ds, cogsrc.DataName, &RasterOptions{Frame: &frame})
		if err != nil {
			return nil, fmt.Errorf("source: raster %q: %w", a.Key, err)
		}
		tiles = append(tiles, mosaicTile{key: a.Key, raster: r})
	}
	return newCOGMosaic(tiles)
}

func readLockedCOG(root *os.Root, asset LockedCOG) ([]byte, error) {
	f, err := root.Open(asset.Key)
	if err != nil {
		return nil, fmt.Errorf("source: locked COG %q: %w", asset.Key, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != asset.Size {
		return nil, fmt.Errorf("source: locked COG %q size/type changed", asset.Key)
	}
	// Limit the read as well as checking Stat, so a file growing during the
	// read cannot exceed its reserved bytes by more than the sentinel byte.
	data, err := io.ReadAll(io.LimitReader(f, asset.Size+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	want, _ := hex.DecodeString(asset.SHA256)
	if int64(len(data)) != asset.Size || !bytes.Equal(sum[:], want) {
		return nil, fmt.Errorf("source: locked COG %q SHA-256 or size changed", asset.Key)
	}
	return data, nil
}

func mosaicGrid(g space.Grid) bool {
	t := g.Transform
	if g.CRS == nil || g.CRS.Code != "EPSG:4326" || g.Rows <= 0 || g.Cols <= 0 || g.Rows > maxMosaicCells/g.Cols {
		return false
	}
	if t[0] <= 0 || t[4] >= 0 || t[1] != 0 || t[3] != 0 {
		return false
	}
	for _, a := range t {
		if math.IsNaN(a) || math.IsInf(a, 0) {
			return false
		}
	}
	x, north := g.Centre(0, 0)
	_, south := g.Centre(g.Rows-1, 0)
	return math.Abs(x) <= 180+1e-8 && north <= 90+1e-8 && south >= -90-1e-8 && float64(g.Cols)*t[0] < 180
}

// latticeOffset tolerates only small floating point metadata roundoff, with
// the tolerance expressed in source cell units.
func latticeOffset(delta, spacing float64) (int, bool) {
	cells := delta / spacing
	i := math.Round(cells)
	if math.Abs(cells-i) > 1e-5 || math.Abs(i) > maxMosaicCells || math.IsNaN(i) || math.IsInf(i, 0) {
		return 0, false
	}
	return int(i), true
}

func newCOGMosaic(tiles []mosaicTile) (*COGMosaic, error) {
	if len(tiles) == 0 {
		return nil, fmt.Errorf("source: mosaic has no tiles")
	}
	base := tiles[0].raster.Grid()
	if !mosaicGrid(base) {
		return nil, fmt.Errorf("source: %q needs a north-up EPSG:4326 mosaic grid", tiles[0].key)
	}
	t := base.Transform
	r0, c0, r1, c1 := 0, 0, base.Rows, base.Cols
	for i := range tiles {
		tile := &tiles[i]
		grid := tile.raster.Grid()
		a := grid.Transform
		if !mosaicGrid(grid) || math.Abs(a[0]/t[0]-1)*float64(grid.Cols) > 1e-5 || math.Abs(a[4]/t[4]-1)*float64(grid.Rows) > 1e-5 {
			return nil, fmt.Errorf("source: %q does not share the north-up EPSG:4326 sample spacing", tile.key)
		}
		// Unwrap longitude around the first tile to allow a small mosaic at
		// the antimeridian. The width check below excludes ambiguous spans.
		row, rok := latticeOffset(a[5]-t[5], t[4])
		col, cok := latticeOffset(space.WrapLon(a[2]-t[2]), t[0])
		if !rok || !cok {
			return nil, fmt.Errorf("source: %q is off the mosaic lattice", tile.key)
		}
		tile.row, tile.col = row, col
		r0, c0 = min(r0, row), min(c0, col)
		r1, c1 = max(r1, row+grid.Rows), max(c1, col+grid.Cols)
	}
	rows, cols := r1-r0, c1-c0
	if rows > maxMosaicCells/cols || float64(cols)*t[0] >= 180 {
		return nil, fmt.Errorf("source: mosaic lattice exceeds local cell or longitude span limit")
	}
	for i := range tiles {
		tiles[i].row -= r0
		tiles[i].col -= c0
	}
	t[2] += float64(c0) * t[0]
	t[5] += float64(r0) * t[4]
	return &COGMosaic{grid: space.Grid{CRS: base.CRS, Transform: t, Rows: rows, Cols: cols}, tiles: tiles}, nil
}

func (m *COGMosaic) Bounds(context.Context) (space.Box, error) { return boundsOf(m.grid) }

func (m *COGMosaic) Frame() space.Frame {
	return space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
}

func (m *COGMosaic) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r := &warp.Raster{Grid: m.grid, Read: m.read, MaxCells: maxMosaicReadCells}
	return warp.Fill(ctx, r, warp.Bilinear, w.Grid(), nil, dst, valid)
}

// read assembles the requested source block on the common lattice. It reads
// the neighboring tiles themselves, allowing the existing bilinear sampler to
// interpolate over an internal tile edge exactly as over any other cell edge.
func (m *COGMosaic) read(ctx context.Context, row, col, rows, cols int) ([]float64, error) {
	data := make([]float64, rows*cols)
	for i := range data {
		data[i] = math.NaN()
	}
	for _, tile := range m.tiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		grid := tile.raster.Grid()
		r0, c0 := max(row, tile.row), max(col, tile.col)
		r1, c1 := min(row+rows, tile.row+grid.Rows), min(col+cols, tile.col+grid.Cols)
		if r0 >= r1 || c0 >= c1 {
			continue
		}
		values, err := tile.raster.read(ctx, r0-tile.row, c0-tile.col, r1-r0, c1-c0)
		if err != nil {
			return nil, fmt.Errorf("source: read %q: %w", tile.key, err)
		}
		for r := r0; r < r1; r++ {
			for c := c0; c < c1; c++ {
				v := values[(r-r0)*(c1-c0)+c-c0]
				if math.IsNaN(v) {
					continue
				}
				i := (r-row)*cols + c - col
				if !math.IsNaN(data[i]) && data[i] != v {
					return nil, fmt.Errorf("source: conflicting overlapping COG posts at mosaic row %d, column %d", r, c)
				}
				data[i] = v
			}
		}
	}
	return data, nil
}
