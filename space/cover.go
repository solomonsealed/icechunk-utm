package space

import "math"

// A Box is a box of longitude and latitude in WGS 84. East below West means
// the box crosses the antimeridian.
type Box struct {
	West, South, East, North float64
}

// split returns the box's parts on either side of the antimeridian.
func (b Box) split() []Box {
	if b.West <= b.East {
		return []Box{b}
	}
	return []Box{{b.West, b.South, 180, b.North}, {-180, b.South, b.East, b.North}}
}

// Centre returns the box's centre.
func (b Box) Centre() (lon, lat float64) {
	east := b.East
	if b.West > b.East {
		east += 360
	}
	return WrapLon((b.West + east) / 2), (b.South + b.North) / 2
}

// ZoneParts divides a WGS 84 box (longitude and latitude in degrees) at the
// UTM strip meridians, the two polar limits and the antimeridian. Parts run
// south to north, then west to east along the box, including across the
// antimeridian. Polar bands are cut only at the antimeridian.
//
// Each part has one zone that holds it. Its window may still be too large to
// read in one go. Longitudes outside [-180, 180] are wrapped, and an eastward
// span of 360 degrees or more covers the whole world in longitude. Invalid
// or zero-area boxes return nil.
func ZoneParts(b Box) []Box {
	if !(b.South >= -90 && b.South < b.North && b.North <= 90) ||
		math.IsNaN(b.West) || math.IsInf(b.West, 0) ||
		math.IsNaN(b.East) || math.IsInf(b.East, 0) {
		return nil
	}
	if b.East-b.West >= 360 {
		b.West, b.East = -180, 180
	} else {
		if b.West < -180 || b.West > 180 {
			b.West = WrapLon(b.West)
		}
		if b.East < -180 || b.East > 180 {
			b.East = WrapLon(b.East)
		}
		// The two representations of the antimeridian coincide. Only
		// the positive span handled above denotes the whole world.
		if b.West == -180 && b.East == 180 {
			return nil
		}
	}
	var parts []Box
	for _, north := range []float64{UTMSouth, UTMNorth, b.North} {
		if north <= b.South || north > b.North {
			continue
		}
		band := Box{b.West, b.South, b.East, north}
		b.South = north
		polar := band.North <= UTMSouth || band.South >= UTMNorth
		for _, part := range band.split() {
			if part.West >= part.East {
				continue
			}
			if !polar {
				for z := Zone(1); z < 60; z++ {
					edge := z.CentralMeridian() + 3
					if edge >= part.East {
						break
					}
					if edge > part.West {
						parts = append(parts, Box{part.West, part.South, edge, part.North})
						part.West = edge
					}
				}
			}
			parts = append(parts, part)
		}
	}
	return parts
}

// Cover returns one window per zone holding part of the box, overlap included,
// clipped to the zone's array. A window is a rectangle in the zone's
// coordinates, so it can hold cells outside the box.
func Cover(b Box, level Level) []Window { return cover(b, level, OverlapM) }

// Primary returns one window per zone the box's points belong to, ignoring
// overlap. Reading these covers the box with the fewest zones.
func Primary(b Box, level Level) []Window { return cover(b, level, 0) }

// Fit returns the window of the zone that holds the whole box, the one its
// centre belongs to. Any box up to 10 km on a side fits.
func Fit(b Box, level Level) (Window, bool) {
	lon, lat := b.Centre()
	z := ZoneOf(lon, lat)
	east := b.East
	if b.West > b.East {
		east += 360
	}
	const n = 16
	for i := 0; i <= n; i++ {
		for j := 0; j <= n; j++ {
			if i != 0 && i != n && j != 0 && j != n {
				continue
			}
			plon := b.West + (east-b.West)*float64(i)/n
			plat := b.South + (b.North-b.South)*float64(j)/n
			if !z.Holds(plon, plat) {
				return Window{}, false
			}
		}
	}
	var w Window
	ok := false
	for _, part := range b.split() {
		if pw, good := z.window(part, level, OverlapM); good {
			w, ok = unionWindow(w, ok, pw), true
		}
	}
	return w, ok
}

func cover(b Box, level Level, overlap float64) []Window {
	var out []Window
	for _, z := range Zones() {
		var w Window
		ok := false
		for _, part := range b.split() {
			if pw, good := z.window(part, level, overlap); good {
				w, ok = unionWindow(w, ok, pw), true
			}
		}
		if ok {
			out = append(out, w)
		}
	}
	return out
}

func unionWindow(a Window, have bool, b Window) Window {
	if !have {
		return b
	}
	r0, c0 := min(a.Row, b.Row), min(a.Col, b.Col)
	r1, c1 := max(a.Row+a.Rows, b.Row+b.Rows), max(a.Col+a.Cols, b.Col+b.Cols)
	return Window{a.Zone, a.Level, r0, c0, r1 - r0, c1 - c0}
}

// window returns the rectangle of cells holding a part of a box that doesn't
// cross the antimeridian, clipped to what the zone holds with the given overlap.
func (z Zone) window(b Box, level Level, overlap float64) (Window, bool) {
	dlat := overlap / minMPerDegLat
	south, north := b.South, b.North
	west, east := b.West, b.East
	switch z {
	case UPSNorth:
		south = max(south, UTMNorth-dlat)
	case UPSSouth:
		north = min(north, UTMSouth+dlat)
	default:
		south, north = max(south, UTMSouth-dlat), min(north, UTMNorth+dlat)
	}
	if south > north {
		return Window{}, false
	}
	if z.IsUTM() {
		// The widest the strip gets in degrees, at the box's most poleward latitude.
		lat := south
		if math.Abs(north) > math.Abs(south) {
			lat = north
		}
		hw := 3 + overlap/ParallelRadius(lat)*180/math.Pi
		cm := z.CentralMeridian()
		w, e := math.Inf(1), math.Inf(-1)
		for _, k := range []float64{-360, 0, 360} {
			pw, pe := max(west+k, cm-hw), min(east+k, cm+hw)
			if pw <= pe {
				w, e = min(w, pw), max(e, pe)
			}
		}
		if w > e {
			return Window{}, false
		}
		west, east = w, e
	}
	xmin, ymin, xmax, ymax, ok := z.rect(west, south, east, north)
	if !ok {
		return Window{}, false
	}
	l := Layout{z, level}
	c := level.Cell()
	rows, cols := l.Shape()
	r0 := math.Floor((l.YEdge(0) - ymax) / c)
	r1 := math.Ceil((l.YEdge(0) - ymin) / c)
	c0 := math.Floor((xmin - l.XEdge(0)) / c)
	c1 := math.Ceil((xmax - l.XEdge(0)) / c)
	// Cells are half-open, as CellOf has them, so an extent with no width or
	// height on a cell edge, such as a point, is in the cell east or south of it.
	r1, c1 = max(r1, r0+1), max(c1, c0+1)
	r0, c0 = max(r0, 0), max(c0, 0)
	r1, c1 = min(r1, float64(rows)), min(c1, float64(cols))
	if r0 >= r1 || c0 >= c1 {
		return Window{}, false
	}
	return Window{z, level, uint64(r0), uint64(c0), uint64(r1 - r0), uint64(c1 - c0)}, true
}

// rect returns the bounding rectangle of a longitude and latitude box in the
// zone's coordinates. The projections are one-to-one here, so the image of the
// box's edges bounds it. Between samples an edge can only bulge a little, which
// the pad covers: at most 2% of the longest chord for the turn between samples.
func (z Zone) rect(west, south, east, north float64) (xmin, ymin, xmax, ymax float64, ok bool) {
	const n = 128
	xmin, ymin = math.Inf(1), math.Inf(1)
	xmax, ymax = math.Inf(-1), math.Inf(-1)
	c := z.CRS()
	chord := 0.0
	walk := func(lon0, lat0, lon1, lat1 float64) {
		px, py, have := 0.0, 0.0, false
		for i := 0; i <= n; i++ {
			t := float64(i) / n
			x, y, err := c.Forward(WrapLon(lon0+(lon1-lon0)*t), lat0+(lat1-lat0)*t)
			if err != nil {
				have = false
				continue
			}
			xmin, xmax = min(xmin, x), max(xmax, x)
			ymin, ymax = min(ymin, y), max(ymax, y)
			if have {
				chord = max(chord, math.Hypot(x-px, y-py))
			}
			px, py, have, ok = x, y, true, true
		}
	}
	walk(west, south, east, south)
	walk(east, south, east, north)
	walk(east, north, west, north)
	walk(west, north, west, south)
	pad := 0.02 * chord
	return xmin - pad, ymin - pad, xmax + pad, ymax + pad, ok
}
