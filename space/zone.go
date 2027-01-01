package space

import (
	"fmt"
	"math"
	"strconv"
	"sync"

	geozarr "github.com/solomonsealed/geozarr-go"
)

// A Zone is one of the grid's 62 arrays: the UTM strips 1 to 60 and the two
// polar caps. A strip is one array from 80°S to 84°N in its EPSG:326zz
// coordinates: south of the equator northings are negative, and EPSG:327zz is
// the same grid shifted by exactly 10,000 km.
type Zone uint8

// The polar zones.
const (
	UPSNorth Zone = 61
	UPSSouth Zone = 62
)

// The latitude limits of the strips. UPS covers the caps beyond them.
const (
	UTMSouth = -80.0
	UTMNorth = 84.0

	// metres per degree of latitude at its smallest, the equator, so the
	// overlap in latitude is never shorter than OverlapM.
	minMPerDegLat = 110_574.0
)

// Zones returns every zone: 1 to 60, then the caps.
func Zones() []Zone {
	z := make([]Zone, 62)
	for i := range z {
		z[i] = Zone(i + 1)
	}
	return z
}

// IsUTM reports whether z is a strip.
func (z Zone) IsUTM() bool { return z >= 1 && z <= 60 }

// String returns the zone's id: 01 … 60, upsn, upss.
func (z Zone) String() string {
	switch z {
	case UPSNorth:
		return "upsn"
	case UPSSouth:
		return "upss"
	}
	return fmt.Sprintf("%02d", uint8(z))
}

// ParseZone returns the zone with an id.
func ParseZone(s string) (Zone, error) {
	switch s {
	case "upsn":
		return UPSNorth, nil
	case "upss":
		return UPSSouth, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 60 {
		return 0, fmt.Errorf("space: no zone %q", s)
	}
	return Zone(n), nil
}

// EPSG returns the code arrays are labelled with. Southern windows of a strip
// export as EPSG()+100 after adding 10,000,000 m to y.
func (z Zone) EPSG() int {
	switch z {
	case UPSNorth:
		return 5041
	case UPSSouth:
		return 5042
	}
	return 32600 + int(z)
}

var (
	crsOnce [63]sync.Once
	crs     [63]*geozarr.CRS
)

// CRS returns the zone's coordinate reference system.
func (z Zone) CRS() *geozarr.CRS {
	crsOnce[z].Do(func() {
		c, err := geozarr.CRSFromCode(fmt.Sprintf("EPSG:%d", z.EPSG()))
		if err != nil {
			panic(err) // built-in codes, covered by the tests
		}
		crs[z] = c
	})
	return crs[z]
}

// CentralMeridian returns a strip's central meridian. It is 0 for the caps.
func (z Zone) CentralMeridian() float64 {
	if !z.IsUTM() {
		return 0
	}
	return -183 + 6*float64(z)
}

// Extent returns the array's extent in the zone's coordinates, in metres.
// Every edge is a whole number of 100 km squares, so every level divides it.
func (z Zone) Extent() (xmin, ymin, xmax, ymax int64) {
	if z.IsUTM() {
		return 100_000, -9_000_000, 900_000, 9_400_000
	}
	return 0, 0, 4_000_000, 4_000_000
}

// ZoneOf returns the zone a point belongs to, ignoring overlap. It uses floor,
// so a longitude just west of a zone edge stays in the western zone.
func ZoneOf(lon, lat float64) Zone {
	switch {
	case lat >= UTMNorth:
		return UPSNorth
	case lat < UTMSouth:
		return UPSSouth
	}
	// 180° and -180° are the same meridian, the western edge of zone 1.
	n := int(math.Floor(remEuclid(lon+180, 360)/6)) + 1
	return Zone(min(max(n, 1), 60))
}

// Holds reports whether the zone's array holds a point: its own strip plus
// OverlapM beyond it.
func (z Zone) Holds(lon, lat float64) bool { return z.excess(lon, lat) <= 0 }

// excess is how far a point lies beyond what the zone holds, in metres, and
// negative inside. Only its sign is exact in latitude, where it uses the
// smallest metres per degree.
func (z Zone) excess(lon, lat float64) float64 {
	dlat := OverlapM / minMPerDegLat
	switch z {
	case UPSNorth:
		return (UTMNorth - dlat - lat) * minMPerDegLat
	case UPSSouth:
		return (lat - UTMSouth - dlat) * minMPerDegLat
	}
	e := (math.Abs(z.LonOffset(lon))-3)*math.Pi/180*ParallelRadius(lat) - OverlapM
	e = max(e, (lat-UTMNorth-dlat)*minMPerDegLat)
	return max(e, (UTMSouth-dlat-lat)*minMPerDegLat)
}

// LonOffset returns a longitude relative to the central meridian, in
// (-180, 180].
func (z Zone) LonOffset(lon float64) float64 { return WrapLon(lon - z.CentralMeridian()) }

// WrapLon wraps a longitude to (-180, 180].
func WrapLon(lon float64) float64 {
	w := lon + 180
	if w < 0 || w >= 360 { // the remainder is slow, and most longitudes are in range
		w = remEuclid(w, 360)
	}
	w -= 180
	if w == -180 {
		return 180
	}
	return w
}

// ParallelRadius returns the radius of the parallel at lat on the WGS 84
// ellipsoid: metres per radian of longitude.
func ParallelRadius(lat float64) float64 {
	e2 := wgs84F * (2 - wgs84F)
	s, c := math.Sincos(lat * math.Pi / 180)
	return wgs84A / math.Sqrt(1-e2*s*s) * c
}

func remEuclid(a, b float64) float64 {
	r := math.Mod(a, b)
	if r < 0 {
		r += b
	}
	return r
}

// ScaleAt returns the zone's scale factor at (x, y), grid metres per ground
// metre, from the ground distance of a short grid step. The projections are
// conformal, so one direction is enough.
func (z Zone) ScaleAt(x, y float64) (float64, error) {
	const h = 10.0
	c := z.CRS()
	lon1, lat1, err := c.Inverse(x, y-h)
	if err != nil {
		return 0, err
	}
	lon2, lat2, err := c.Inverse(x, y+h)
	if err != nil {
		return 0, err
	}
	lat := (lat1 + lat2) / 2
	if math.Abs(lat) > 89.99 { // too close to the pole for this difference
		x, y = x+50_000, y+50_000
		return z.ScaleAt(x, y)
	}
	e2 := wgs84F * (2 - wgs84F)
	s, cl := math.Sincos(lat * math.Pi / 180)
	w := 1 - e2*s*s
	meridian := wgs84A * (1 - e2) / (w * math.Sqrt(w))
	dn := (lat2 - lat1) * math.Pi / 180 * meridian
	de := WrapLon(lon2-lon1) * math.Pi / 180 * wgs84A / math.Sqrt(w) * cl
	return 2 * h / math.Hypot(dn, de), nil
}

// Convergence returns grid convergence at (x, y) in degrees: the angle from
// true north to grid north, positive where grid north lies east of true north.
func (z Zone) Convergence(x, y float64) (float64, error) {
	c := z.CRS()
	lon, lat, err := c.Inverse(x, y)
	if err != nil {
		return 0, err
	}
	const dlat = 1e-4
	lat0, lat1 := lat-dlat, lat+dlat
	if lat1 > 90 {
		lat0, lat1 = lat-2*dlat, lat
	}
	if lat0 < -90 {
		lat0, lat1 = lat, lat+2*dlat
	}
	x0, y0, err := c.Forward(lon, lat0)
	if err != nil {
		return 0, err
	}
	x1, y1, err := c.Forward(lon, lat1)
	if err != nil {
		return 0, err
	}
	return math.Atan2(x0-x1, y1-y0) * 180 / math.Pi, nil
}
