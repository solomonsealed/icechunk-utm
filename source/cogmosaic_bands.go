package source

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
)

// MosaicTile is an already-open DEM raster. The caller owns its input
// identity, lifetime and the selection of tiles (including sampling halo)
// for the destination window.
type MosaicTile struct {
	Key    string
	Raster *Raster
}

// RasterMosaic samples a bounded group of EPSG:4326 DEM rasters directly on
// their native posts, including changes in longitude spacing between latitude
// bands. All tiles share a latitude lattice. Every occupied latitude row has
// one longitude lattice; tiles on that row can meet or share agreeing posts.
// Longitude indices are periodic around the antimeridian. Missing neighbors
// contribute invalid samples. RasterMosaic is a per-window sampler; the
// enclosing Source supplies its inventory, coverage and tile routing.
//
// The sampler keeps each latitude row's actual longitude resolution. A
// bilinear sample obtains its two longitude neighbors in each of the two
// adjacent latitude rows, combines the four original post weights, and
// requires at least half the total weight to be valid, as warp.Bilinear does.
// There is no intermediate raster or independent tile warp.
type RasterMosaic struct {
	north, dy float64
	tiles     []rasterMosaicTile
	bands     []mosaicBand
}

type rasterMosaicTile struct {
	key                  string
	raster               *Raster
	row, rows, cols      int
	lon, dx              float64
	blockRows, blockCols int
}

type mosaicBandTile struct {
	tile int
	col  int
	// alone reports that no other tile of the band holds a post of this one,
	// so a post read from it needs no comparison.
	alone bool
}

// mosaicBand is a consecutive set of source rows having the same available
// tiles. Unlike a uniform raster, its longitude spacing can change at an
// adjacent band's boundary.
type mosaicBand struct {
	first, end int
	lon, dx    float64
	period     int
	tiles      []mosaicBandTile
}

const maxBandMosaicReadCells = 16 << 20
const mosaicMaxSubsamples = 8 // match warp's bounded per-axis supersampling

// NewRasterMosaic validates the native latitude and longitude lattices of the
// provided DEMs. They must be north-up, unshifted WGS84/EGM2008 rasters using
// bilinear sampling. Longitude spacing on any row must divide 360 degrees;
// distinct latitude bands may have different spacings, including noninteger
// ratios. Mixed spacings on the same occupied row are ambiguous and refused.
// The public GLO-30 COG layout has removed its duplicate south/east posts,
// so adjacent different-resolution bands have disjoint row ranges.
func NewRasterMosaic(tiles []MosaicTile) (*RasterMosaic, error) {
	if len(tiles) == 0 {
		return nil, fmt.Errorf("source: raster mosaic needs at least one tile")
	}
	tiles = slices.Clone(tiles)
	slices.SortFunc(tiles, func(a, b MosaicTile) int { return strings.Compare(a.Key, b.Key) })
	m := &RasterMosaic{}
	var edges []int
	for i, t := range tiles {
		if t.Key == "" || (i > 0 && tiles[i-1].Key == t.Key) || t.Raster == nil {
			return nil, fmt.Errorf("source: invalid or duplicate mosaic tile %q", t.Key)
		}
		r := t.Raster
		g := r.Grid()
		f := r.Frame()
		if !mosaicGrid(g) || r.shift != nil || f.Horizontal != space.WGS84 || f.Vertical != "EGM2008" || r.opts.Kernel != warp.Bilinear {
			return nil, fmt.Errorf("source: %q needs an unshifted north-up EPSG:4326 EGM2008 bilinear raster", t.Key)
		}
		lon, north := g.Centre(0, 0)
		dy, dx := -g.Transform[4], g.Transform[0]
		if i == 0 {
			m.north, m.dy = north, dy
		}
		row, aligned := latticeOffset(m.north-north, m.dy)
		if !aligned || dy < 180.0/maxMosaicCells || math.Abs(dy/m.dy-1)*float64(g.Rows) > 1e-5 {
			return nil, fmt.Errorf("source: %q does not share the mosaic latitude lattice", t.Key)
		}
		if _, ok := latticeOffset(360, dx); !ok {
			return nil, fmt.Errorf("source: %q longitude spacing does not divide 360 degrees", t.Key)
		}
		chunks := r.v.Array.Chunks()
		br, bc := int(min(chunks[r.ry], uint64(g.Rows))), int(min(chunks[r.rx], uint64(g.Cols)))
		if br <= 0 || bc <= 0 || br > maxBandMosaicReadCells/bc {
			return nil, fmt.Errorf("%w: source block of %q", warp.ErrTooLarge, t.Key)
		}
		m.tiles = append(m.tiles, rasterMosaicTile{key: t.Key, raster: r, row: row, rows: g.Rows, cols: g.Cols, lon: lon, dx: dx, blockRows: br, blockCols: bc})
		edges = append(edges, row, row+g.Rows)
	}
	slices.Sort(edges)
	edges = slices.Compact(edges)
	for i := 0; i+1 < len(edges); i++ {
		b := mosaicBand{first: edges[i], end: edges[i+1]}
		for j, t := range m.tiles {
			if t.row > b.first || t.row+t.rows < b.end {
				continue
			}
			if len(b.tiles) == 0 {
				b.lon, b.dx = t.lon, t.dx
				b.period, _ = latticeOffset(360, b.dx)
			}
			col, aligned := latticeOffset(space.WrapLon(t.lon-b.lon), b.dx)
			if !aligned || math.Abs(t.dx/b.dx-1)*float64(t.cols) > 1e-5 {
				return nil, fmt.Errorf("source: %q has incompatible longitude spacing or alignment in overlapping latitude rows", t.key)
			}
			b.tiles = append(b.tiles, mosaicBandTile{tile: j, col: col})
		}
		if len(b.tiles) > 0 {
			for j := range b.tiles {
				b.tiles[j].alone = m.alone(&b, j)
			}
			m.bands = append(m.bands, b)
		}
	}
	return m, nil
}

// alone reports whether tile j of a band shares no column with another.
func (m *RasterMosaic) alone(b *mosaicBand, j int) bool {
	t := b.tiles[j]
	for k, o := range b.tiles {
		if k != j && (periodicCol(o.col-t.col, b.period) < m.tiles[t.tile].cols || periodicCol(t.col-o.col, b.period) < m.tiles[o.tile].cols) {
			return false
		}
	}
	return true
}

func (m *RasterMosaic) band(row int) *mosaicBand {
	i := sort.Search(len(m.bands), func(i int) bool { return m.bands[i].end > row })
	if i < len(m.bands) && m.bands[i].first <= row {
		return &m.bands[i]
	}
	return nil
}

// finestSpacing includes the adjacent source rows of every possible sample
// in a destination cell's latitude span. Use only tiles whose posts could
// contribute within the cell's longitude span, including a one-post halo.
// Unrelated tiles elsewhere in the window must not change sampling density.
func (m *RasterMosaic) finestSpacing(south, north, centreLon, west, east float64) float64 {
	first := int(math.Floor((m.north - north) / m.dy))
	last := int(math.Floor((m.north-south)/m.dy)) + 1
	// Inside one band there is nothing to choose. If its tiles are all out of
	// reach, no sample of the cell is valid, whatever their density.
	if b := m.band(first); b != nil && last < b.end {
		return b.dx
	}
	dx := math.Inf(1)
	for _, b := range m.bands {
		if b.end <= first || b.first > last || b.dx >= dx {
			continue
		}
		for _, bt := range b.tiles {
			t := m.tiles[bt.tile]
			x := space.WrapLon(t.lon - centreLon)
			first, end := x-b.dx, x+float64(t.cols)*b.dx
			for _, shift := range [3]float64{-360, 0, 360} {
				if first+shift <= east && end+shift >= west {
					dx = b.dx
					break
				}
			}
			if dx == b.dx {
				break
			}
		}
	}
	return dx
}

type mosaicBlockKey struct{ tile, row, col int }
type mosaicReadBlock struct {
	values []float64
	cols   int
}

// Decoded source blocks are local to one Fill. Matching the underlying COG
// array chunk layout prevents an individual post lookup from issuing a range
// read. Bound their total decoded cells, including edge and overlapping blocks.
type mosaicSampler struct {
	m      *RasterMosaic
	ctx    context.Context
	blocks map[mosaicBlockKey]mosaicReadBlock
	cells  int
	near   mosaicNear
}

// mosaicNear is the block that held the last post read, if no other tile of
// its band holds the same posts. Nearly every sample has its four posts in it.
type mosaicNear struct {
	band       *mosaicBand
	row, col   int // of the block's first post, in the band's columns
	rows, cols int
	values     []float64
}

// sample interpolates between four valid posts of the block as bilinear does,
// term by term, so that a value doesn't depend on which of the two found it.
func (n *mosaicNear) sample(lon, v float64) (float64, bool) {
	if n.band == nil {
		return 0, false
	}
	u := space.WrapLon(lon-n.band.lon) / n.band.dx
	row, col := int(math.Floor(v)), int(math.Floor(u))
	r, c := row-n.row, col-n.col
	if r < 0 || c < 0 || r+1 >= n.rows || c+1 >= n.cols {
		return 0, false
	}
	fx, fy := u-float64(col), v-float64(row)
	var sum, weight float64
	for j, wy := range [2]float64{1 - fy, fy} {
		posts := n.values[(r+j)*n.cols+c:][:2]
		for i, wx := range [2]float64{1 - fx, fx} {
			w := float64(wx * wy)
			sum += posts[i] * w
			weight += w
		}
	}
	return sum / weight, !math.IsNaN(sum)
}

func (s *mosaicSampler) pixel(tile, row, col int) (float64, error) {
	t := s.m.tiles[tile]
	r0, c0 := row/t.blockRows*t.blockRows, col/t.blockCols*t.blockCols
	key := mosaicBlockKey{tile, r0, c0}
	b, ok := s.blocks[key]
	if !ok {
		if err := s.ctx.Err(); err != nil {
			return 0, err
		}
		rows, cols := min(t.blockRows, t.rows-r0), min(t.blockCols, t.cols-c0)
		if rows*cols > maxBandMosaicReadCells-s.cells {
			return 0, fmt.Errorf("%w: raster mosaic decoded source blocks exceed %d cells", warp.ErrTooLarge, maxBandMosaicReadCells)
		}
		values, err := t.raster.read(s.ctx, r0, c0, rows, cols)
		if err != nil {
			return 0, fmt.Errorf("source: read %q: %w", t.key, err)
		}
		if len(values) != rows*cols {
			return 0, fmt.Errorf("source: %q returned an incomplete mosaic block", t.key)
		}
		b = mosaicReadBlock{values: values, cols: cols}
		s.blocks[key] = b
		s.cells += len(values)
	}
	return b.values[(row-r0)*b.cols+col-c0], nil
}

func periodicCol(i, period int) int { return (i%period + period) % period }

func (s *mosaicSampler) post(b *mosaicBand, row, col int) (float64, error) {
	value := math.NaN()
	for _, p := range b.tiles {
		t := s.m.tiles[p.tile]
		c := periodicCol(col-p.col, b.period)
		if c >= t.cols {
			continue
		}
		v, err := s.pixel(p.tile, row-t.row, c)
		if err != nil {
			return 0, err
		}
		if p.alone {
			key := mosaicBlockKey{p.tile, (row - t.row) / t.blockRows * t.blockRows, c / t.blockCols * t.blockCols}
			block := s.blocks[key]
			// Only the block's rows in this band: the next can have other tiles.
			top := t.row + key.row
			first, end := max(top, b.first), min(top+len(block.values)/block.cols, b.end)
			s.near = mosaicNear{band: b, row: first, col: col - c + key.col, rows: end - first, cols: block.cols, values: block.values[(first-top)*block.cols:]}
			return v, nil
		}
		if math.IsNaN(v) {
			continue
		}
		if !math.IsNaN(value) && value != v {
			return 0, fmt.Errorf("source: conflicting overlapping COG posts at latitude row %d, longitude column %d", row, periodicCol(col, b.period))
		}
		value = v
	}
	return value, nil
}

func (s *mosaicSampler) bilinear(lon, lat float64) (float64, bool, error) {
	v := (s.m.north - lat) / s.m.dy
	if z, ok := s.near.sample(lon, v); ok {
		return z, true, nil
	}
	row := int(math.Floor(v))
	fy := v - float64(row)
	var sum, weight float64
	for j, wy := range [2]float64{1 - fy, fy} {
		if wy == 0 {
			continue
		}
		b := s.m.band(row + j)
		if b == nil {
			continue
		}
		u := space.WrapLon(lon-b.lon) / b.dx
		col := int(math.Floor(u))
		fx := u - float64(col)
		for i, wx := range [2]float64{1 - fx, fx} {
			w := float64(wx * wy)
			if w == 0 {
				continue
			}
			z, err := s.post(b, row+j, col+i)
			if err != nil {
				return 0, false, err
			}
			if !math.IsNaN(z) {
				sum += z * w
				weight += w
			}
		}
	}
	if weight < 0.5 {
		return 0, false, nil
	}
	return sum / weight, true, nil
}

type mosaicPosition struct {
	lon, lat float64
	ok       bool
}

// positionCells is the side in cells of the squares whose positions are
// interpolated together. The squares lie on multiples of it in the zone's own
// rows and columns, so a cell's position doesn't depend on the window.
const positionCells = 16

// mosaicPositions gives the longitude and latitude of any point of a window. In
// each square it projects nine points exactly and interpolates biquadratically
// between them, if that agrees with the exact inverse at four more points to a
// hundred-thousandth of the distance between two source rows, 0.3 mm for GLO-30.
// Elsewhere, as within about 60 km of a pole at 25 m, every position is exact.
// Which tiles a window has makes no difference, because the router can split
// windows.
type mosaicPositions struct {
	l       space.Layout
	crs     *geozarr.CRS
	tol     float64 // degrees of latitude
	first   uint64  // the first square's column
	row     uint64  // the row of squares held
	squares []positionSquare
}

type positionSquare struct {
	smooth   bool
	lon, lat [9]float64
}

func newMosaicPositions(m *RasterMosaic, w space.Window) *mosaicPositions {
	p := &mosaicPositions{l: w.Layout(), crs: w.Zone.CRS(), tol: 1e-5 * m.dy, first: w.Col / positionCells, row: math.MaxUint64}
	p.squares = make([]positionSquare, (w.Col+w.Cols-1)/positionCells-p.first+1)
	return p
}

// exact inverts the point at a fractional row and column of the zone's array.
func (p *mosaicPositions) exact(row, col uint64, fx, fy float64) mosaicPosition {
	c := p.l.Level.Cell()
	lon, lat, err := p.crs.Inverse(p.l.XEdge(col)+fx*c, p.l.YEdge(row)-fy*c)
	return mosaicPosition{lon: lon, lat: lat, ok: err == nil && !math.IsNaN(lon) && !math.IsNaN(lat) && !math.IsInf(lon, 0) && !math.IsInf(lat, 0)}
}

// quadratic returns the weights of the nodes at 0, 1/2 and 1.
func quadratic(t float64) [3]float64 {
	return [3]float64{(2*t - 1) * (t - 1), 4 * t * (1 - t), t * (2*t - 1)}
}

func (q *positionSquare) at(tx, ty float64) mosaicPosition {
	wx, wy := quadratic(tx), quadratic(ty)
	p := mosaicPosition{ok: true}
	for j, w := range wy {
		lon, lat := q.lon[3*j:][:3], q.lat[3*j:][:3]
		p.lon += w * (lon[0]*wx[0] + lon[1]*wx[1] + lon[2]*wx[2])
		p.lat += w * (lat[0]*wx[0] + lat[1]*wx[1] + lat[2]*wx[2])
	}
	return p
}

// load works out the squares that hold a row of cells.
func (p *mosaicPositions) load(row uint64) {
	if row/positionCells == p.row {
		return
	}
	p.row = row / positionCells
	r0 := p.row * positionCells
	for i := range p.squares {
		c0 := (p.first + uint64(i)) * positionCells
		q := &p.squares[i]
		q.smooth = false
		mid := p.exact(r0, c0, positionCells/2, positionCells/2)
		smooth := mid.ok
		for k := 0; k < 9 && smooth; k++ {
			e := p.exact(r0, c0, float64(k%3)*positionCells/2, float64(k/3)*positionCells/2)
			q.lon[k], q.lat[k], smooth = mid.lon+space.WrapLon(e.lon-mid.lon), e.lat, e.ok
		}
		for _, t := range [4][2]float64{{0.25, 0.25}, {0.75, 0.25}, {0.25, 0.75}, {0.75, 0.75}} {
			if !smooth {
				break
			}
			e, got := p.exact(r0, c0, t[0]*positionCells, t[1]*positionCells), q.at(t[0], t[1])
			dlon := math.Abs(space.WrapLon(got.lon-e.lon)) * math.Cos(mid.lat*math.Pi/180)
			smooth = e.ok && dlon <= p.tol && math.Abs(got.lat-e.lat) <= p.tol
		}
		q.smooth = smooth
	}
}

// at returns a point of a cell: 0, 0 is its northwest corner.
func (p *mosaicPositions) at(row, col uint64, fx, fy float64) mosaicPosition {
	q := &p.squares[col/positionCells-p.first]
	if !q.smooth {
		return p.exact(row, col, fx, fy)
	}
	return q.at((float64(col%positionCells)+fx)/positionCells, (float64(row%positionCells)+fy)/positionCells)
}

func mosaicSubsamples(dlon, dlat, dx, dy float64) int {
	return min(max(int(math.Ceil(max(dlon/dx, dlat/dy)-1e-6)), 1), mosaicMaxSubsamples)
}

// The per-cell edge changes set the sub-sampling density, using the finer
// longitude spacing of the adjacent source bands. Edge maxima are
// conservative across projection rotation and the antimeridian. Sample
// positions themselves always use the target CRS's exact inverse.
func (m *RasterMosaic) subsamples(centre mosaicPosition, corners [4]mosaicPosition) (int, int) {
	south, north := centre.lat, centre.lat
	west, east := 0.0, 0.0
	for _, p := range corners {
		if !p.ok {
			return mosaicMaxSubsamples, mosaicMaxSubsamples
		}
		south, north = min(south, p.lat), max(north, p.lat)
		x := space.WrapLon(p.lon - centre.lon)
		west, east = min(west, x), max(east, x)
	}
	// A cell surrounding a pole can contain every longitude.
	if east-west > 180 {
		west, east = -180, 180
	}
	dx := m.finestSpacing(south, north, centre.lon, west, east)
	a, b, c, d := corners[0], corners[1], corners[2], corners[3]
	return mosaicSubsamples(max(math.Abs(space.WrapLon(b.lon-a.lon)), math.Abs(space.WrapLon(d.lon-c.lon))), max(math.Abs(b.lat-a.lat), math.Abs(d.lat-c.lat)), dx, m.dy),
		mosaicSubsamples(max(math.Abs(space.WrapLon(c.lon-a.lon)), math.Abs(space.WrapLon(d.lon-b.lon))), max(math.Abs(c.lat-a.lat), math.Abs(d.lat-b.lat)), dx, m.dy)
}

// Fill samples at most one spatial storage chunk. Like warp.Fill, it averages
// bilinear sub-samples when source cells are finer than the output cells,
// bounding their number per axis and requiring at least half to be valid.
// Cells without an answer leave dst and valid untouched.
func (m *RasterMosaic) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.Rows == 0 || w.Cols == 0 {
		return nil
	}
	if !slices.Contains(space.Zones(), w.Zone) || !slices.Contains(space.Levels(), w.Level) || w.Rows > space.ChunkCells || w.Cols > space.ChunkCells || len(dst) < w.Len() || len(valid) < w.Len() {
		return fmt.Errorf("source: invalid raster mosaic destination window %+v", w)
	}
	rows, cols := w.Layout().Shape()
	if w.Row >= rows || w.Col >= cols || w.Rows > rows-w.Row || w.Cols > cols-w.Col {
		return fmt.Errorf("source: raster mosaic destination window outside grid")
	}
	s := mosaicSampler{m: m, ctx: ctx, blocks: map[mosaicBlockKey]mosaicReadBlock{}}
	pos := newMosaicPositions(m, w)
	nrows, ncols := int(w.Rows), int(w.Cols)
	for row := range nrows {
		if err := ctx.Err(); err != nil {
			return err
		}
		ar := w.Row + uint64(row)
		pos.load(ar)
		var left [2]mosaicPosition // the previous cell's eastern corners
		for col := range ncols {
			ac := w.Col + uint64(col)
			// Neighbours in one square share corners.
			corners := [4]mosaicPosition{left[0], pos.at(ar, ac, 1, 0), left[1], pos.at(ar, ac, 1, 1)}
			if col == 0 || ac%positionCells == 0 {
				corners[0], corners[2] = pos.at(ar, ac, 0, 0), pos.at(ar, ac, 0, 1)
			}
			left = [2]mosaicPosition{corners[1], corners[3]}
			centre := pos.at(ar, ac, 0.5, 0.5)
			if !centre.ok {
				continue
			}
			nx, ny := m.subsamples(centre, corners)
			var sum float64
			var n int
			for j := range ny {
				for i := range nx {
					p := centre
					if nx != 1 || ny != 1 {
						p = pos.at(ar, ac, (float64(i)+0.5)/float64(nx), (float64(j)+0.5)/float64(ny))
					}
					if !p.ok {
						continue
					}
					v, ok, err := s.bilinear(p.lon, p.lat)
					if err != nil {
						return err
					}
					if ok {
						sum += v
						n++
					}
				}
			}
			if n > 0 && 2*n >= nx*ny {
				i := row*ncols + col
				dst[i], valid[i] = sum/float64(n), true
			}
		}
	}
	return nil
}
