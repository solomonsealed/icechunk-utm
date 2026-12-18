package glo30

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/solomonsealed/icechunk-utm/space"
)

// Each index bin is a 100 km square of the destination's native grid. A
// 1000-cell output chunk intersects at most four bins. Keep the exact
// conservative tile window in each bin, to reject other tiles in that bin.
const binCells = uint64(space.SquareM / 25)

var errTileLimit = errors.New("glo30: window exceeds its tile limit")

type bin struct {
	zone     space.Zone
	row, col uint64
}

type indexedTile struct {
	id     int
	window space.Window
}

type geometry struct {
	boxes []space.Box
	bins  map[bin][]indexedTile
	bound space.Box
}

func indexCatalog(ctx context.Context, c *Catalog) (geometry, error) {
	g := geometry{
		boxes: make([]space.Box, len(c.tiles)),
		bins:  make(map[bin][]indexedTile),
		bound: space.Box{West: -180, East: 180, South: 90, North: -90},
	}
	for i, tile := range c.tiles {
		if err := ctx.Err(); err != nil {
			return geometry{}, err
		}
		b := tile.footprint()
		g.boxes[i] = b
		g.bound.South, g.bound.North = min(g.bound.South, b.South), max(g.bound.North, b.North)
		for _, w := range space.Cover(b, space.M25) {
			for p := range w.Chunks(binCells) {
				key := bin{w.Zone, p.Row / binCells, p.Col / binCells}
				g.bins[key] = append(g.bins[key], indexedTile{id: i, window: w})
			}
		}
	}
	return g, nil
}

// Bounds holds the entire catalog footprint. Use CoverageAt for a sparse
// plan: the rectangular bounds include gaps in the public inventory.
func (r *Router) Bounds(ctx context.Context) (space.Box, error) {
	return r.geometry.bound, ctx.Err()
}

// CoverageAt returns the same deterministic, halo-expanded footprints used
// by the routing index. The sparse ingest planner can union these footprints
// into candidate chunks, leaving out the rectangles between available tiles.
func (r *Router) CoverageAt(ctx context.Context, level space.Level) ([]space.Box, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if level != space.M25 {
		return nil, fmt.Errorf("glo30: coverage is for the 25 m native layer")
	}
	return slices.Clone(r.geometry.boxes), nil
}

// Frame describes Copernicus DEM heights. GLO-30 uses WGS 84 geographic
// coordinates and EGM2008 orthometric elevations in metres.
func (r *Router) Frame() space.Frame {
	return copernicusFrame()
}

func copernicusFrame() space.Frame {
	return space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
}

// Tiles returns the ordered catalog objects potentially needed to fill an
// output window, including interpolation support across tile edges. This
// reads no COG metadata or pixels. Missing catalog entries are left absent.
// A window is limited to one 25 m output chunk and the configured tile cap.
func (r *Router) Tiles(w space.Window) ([]Tile, error) {
	ids, err := r.tileIDs(w)
	if err != nil {
		return nil, err
	}
	tiles := make([]Tile, len(ids))
	for i, id := range ids {
		tiles[i] = r.catalog.tiles[id]
	}
	return tiles, nil
}

func (r *Router) tileIDs(w space.Window) ([]int, error) {
	if w.Zone < 1 || w.Zone > space.UPSSouth || w.Level != space.M25 ||
		w.Rows == 0 || w.Cols == 0 || w.Rows > space.ChunkCells || w.Cols > space.ChunkCells {
		return nil, fmt.Errorf("glo30: expected a nonempty 25 m window at most one chunk")
	}
	rows, cols := w.Layout().Shape()
	if w.Row >= rows || w.Col >= cols || w.Rows > rows-w.Row || w.Cols > cols-w.Col {
		return nil, fmt.Errorf("glo30: window is outside the zone array")
	}
	var polar space.Box
	if !w.Zone.IsUTM() {
		var err error
		polar, err = polarBounds(w)
		if err != nil {
			return nil, err
		}
	}
	seen := make(map[int]bool)
	var ids []int
	for p := range w.Chunks(binCells) {
		key := bin{w.Zone, p.Row / binCells, p.Col / binCells}
		for _, tile := range r.geometry.bins[key] {
			if seen[tile.id] || !intersects(w, tile.window) ||
				!w.Zone.IsUTM() && !boxesIntersect(polar, r.geometry.boxes[tile.id]) {
				continue
			}
			seen[tile.id] = true
			ids = append(ids, tile.id)
			if len(ids) > r.maxTiles {
				return nil, fmt.Errorf("%w (%d tiles)", errTileLimit, r.maxTiles)
			}
		}
	}
	slices.Sort(ids) // catalog order, independent of bin traversal
	return ids, nil
}

func intersects(a, b space.Window) bool {
	return a.Row < b.Row+b.Rows && b.Row < a.Row+a.Rows && a.Col < b.Col+b.Cols && b.Col < a.Col+a.Cols
}

// UPS longitude wedges all reach toward the pole, so their projected
// bounding rectangles can overlap far from the wedges themselves. Refine
// those candidates with the exact polar stereographic geographic bounds:
// latitude is radial about the pole and longitude is its azimuth. The
// latitude extremes occur at a corner or the closest point to the pole;
// the longitude extremes are at corners unless the rectangle surrounds the
// pole. A pole on an edge or corner only needs the hemisphere or quadrant
// occupied by the interior of the destination cells.
func polarBounds(w space.Window) (space.Box, error) {
	l := w.Layout()
	x0, x1 := l.XEdge(w.Col), l.XEdge(w.Col+w.Cols)
	y0, y1 := l.YEdge(w.Row+w.Rows), l.YEdge(w.Row)
	crs := w.Zone.CRS()
	poleLat := 90.0
	if w.Zone == space.UPSSouth {
		poleLat = -90
	}
	px, py, err := crs.Forward(0, poleLat)
	if err != nil {
		return space.Box{}, err
	}
	closestX, closestY := min(max(px, x0), x1), min(max(py, y0), y1)
	const poleTolerance = 1e-7 // metres; a grid-edge pole may round slightly
	containsPole := px > x0+poleTolerance && px < x1-poleTolerance && py > y0+poleTolerance && py < y1-poleTolerance
	points := [5][2]float64{{x0, y0}, {x0, y1}, {x1, y0}, {x1, y1}, {closestX, closestY}}
	var lons []float64
	b := space.Box{West: -180, East: 180, South: 90, North: -90}
	for i, p := range points {
		lon, lat, err := crs.Inverse(p[0], p[1])
		if err != nil {
			return space.Box{}, err
		}
		b.South, b.North = min(b.South, lat), max(b.North, lat)
		if i < 4 && (math.Abs(p[0]-px) > poleTolerance || math.Abs(p[1]-py) > poleTolerance) {
			lons = append(lons, space.WrapLon(lon))
		}
	}
	const pad = 1e-8 // degrees, for floating-point roundoff
	b.South, b.North = max(-90, b.South-pad), min(90, b.North+pad)
	if !containsPole {
		// The arc opposite the largest gap contains every corner and the
		// intervening rectangle. Unwrap it even when it crosses ±180°.
		slices.Sort(lons)
		largest := math.Inf(-1)
		for i, lon := range lons {
			next := lons[(i+1)%len(lons)]
			gap := next - lon
			if i == len(lons)-1 {
				gap += 360
			}
			if gap > largest {
				largest = gap
				b.West, b.East = space.WrapLon(next-pad), space.WrapLon(lon+pad)
			}
		}
	}
	return b, nil
}

func boxesIntersect(a, b space.Box) bool {
	if a.South > b.North || b.South > a.North {
		return false
	}
	if a.East < a.West {
		a.East += 360
	}
	if b.East < b.West {
		b.East += 360
	}
	for _, shift := range []float64{-360, 0, 360} {
		if a.West <= b.East+shift && b.West+shift <= a.East {
			return true
		}
	}
	return false
}
