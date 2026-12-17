// Package space is the fixed grid as maths: zones, cell sizes, chunks and
// overlap. It does no I/O. Everything else takes its geometry from here, so a
// change that moves any cell is a new GridVersion, not an edit.
package space

const (
	// GridVersion is bumped whenever anything that decides where a cell
	// lands changes.
	GridVersion = 1
	// ChunkCells is the cells per chunk side, at every level.
	ChunkCells = 1000
	// OverlapM is how far past its own strip each zone holds data, in metres.
	OverlapM = 5000.0
	// SquareM is the side of the squares used to name work, in metres.
	SquareM = 100_000

	// FrameName and Epoch are the grid's horizontal frame and the coordinate
	// epoch sources are brought to. Datum is the frame as geozarr-go's
	// CRS.Datum names it.
	FrameName = "WGS 84 (G2296), aligned with ITRF2020"
	Datum     = "World Geodetic System 1984 (G2296)"
	Epoch     = 2020.0

	wgs84A = 6_378_137.0
	wgs84F = 1.0 / 298.257_223_563
)

// WGS84 names the horizontal frame of a source a layer accepts as is.
const WGS84 = "WGS 84"

// A Frame names a source's or layer's horizontal frame and, for heights, its
// vertical datum.
type Frame struct {
	Horizontal string
	Vertical   string
	// Datum is the horizontal frame's datum and realization, as geozarr-go's
	// CRS.Datum names it: "NAD83 (National Spatial Reference System 2011)",
	// say. It is empty if it isn't known, and for plain WGS 84.
	Datum string
	// Epoch is the coordinate epoch of the positions, a decimal year, or 0 if
	// it isn't known.
	Epoch float64
}
