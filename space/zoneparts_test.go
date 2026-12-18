package space

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestZoneParts(t *testing.T) {
	tests := []struct {
		name string
		b    Box
		want []Box
	}{
		{"two strips", Box{-120.16, 47.6, -119.9, 47.61},
			[]Box{{-120.16, 47.6, -120, 47.61}, {-120, 47.6, -119.9, 47.61}}},
		{"antimeridian", Box{179.9, 50, -179.9, 50.1},
			[]Box{{179.9, 50, 180, 50.1}, {-180, 50, -179.9, 50.1}}},
		{"three strips", Box{-121, 47.6, -113, 47.61},
			[]Box{{-121, 47.6, -120, 47.61}, {-120, 47.6, -114, 47.61}, {-114, 47.6, -113, 47.61}}},
		{"northern limit", Box{10, 83.9, 13, 84.1},
			[]Box{{10, 83.9, 12, 84}, {12, 83.9, 13, 84}, {10, 84, 13, 84.1}}},
		{"southern limit", Box{10, -80.1, 13, -79.9},
			[]Box{{10, -80.1, 13, -80}, {10, -80, 12, -79.9}, {12, -80, 13, -79.9}}},
		{"inside", Box{-123.2, 49.2, -123, 49.3},
			[]Box{{-123.2, 49.2, -123, 49.3}}},
		{"exact edges", Box{-126, UTMSouth, -120, UTMNorth},
			[]Box{{-126, UTMSouth, -120, UTMNorth}}},
		{"pole and antimeridian", Box{175, 83.5, -175, 90},
			[]Box{{175, 83.5, 180, 84}, {-180, 83.5, -175, 84}, {175, 84, 180, 90}, {-180, 84, -175, 90}}},
		{"whole polar band", Box{-180, -90, 180, UTMSouth},
			[]Box{{-180, -90, 180, UTMSouth}}},
		{"west at antimeridian", Box{180, 5, -179, 6},
			[]Box{{-180, 5, -179, 6}}},
		{"east at antimeridian", Box{179, 5, -180, 6},
			[]Box{{179, 5, 180, 6}}},
		{"wrapped east", Box{179, 5, 181, 6},
			[]Box{{179, 5, 180, 6}, {-180, 5, -179, 6}}},
		{"wrapped west", Box{-181, 5, -179, 6},
			[]Box{{179, 5, 180, 6}, {-180, 5, -179, 6}}},
		{"wrapped strip", Box{361, 5, 362, 6},
			[]Box{{1, 5, 2, 6}}},
		{"wrapped polar band", Box{350, 86, 10, 87},
			[]Box{{-10, 86, 10, 87}}},
		{"over full turn", Box{10, 85, 380, 86},
			[]Box{{-180, 85, 180, 86}}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			got := ZoneParts(c.b)
			if !slices.Equal(got, c.want) {
				t.Fatalf("ZoneParts(%+v) = %+v, want %+v", c.b, got, c.want)
			}
			checkPartsFit(t, got)
		})
	}
}

func TestZonePartsEmptyOrInvalid(t *testing.T) {
	for _, b := range []Box{
		{1, 2, 1, 3},       // zero width
		{180, 2, -180, 3},  // same meridian
		{-180, 2, -540, 3}, // same meridian after wrapping
		{1, 3, 2, 3},       // zero height
		{1, 3, 2, 2},       // inverted latitude
		{1, -91, 2, 0},     // out-of-range latitude
		{1, 0, 2, 91},
		{math.NaN(), 0, 2, 1},
		{1, 0, math.Inf(1), 1},
		{1, math.NaN(), 2, 1},
	} {
		if got := ZoneParts(b); len(got) != 0 {
			t.Errorf("%+v: got %+v, want no parts", b, got)
		}
	}
}

func checkPartsFit(t *testing.T, parts []Box) {
	t.Helper()
	for _, p := range parts {
		for _, level := range Levels() {
			if _, ok := Fit(p, level); !ok {
				t.Fatalf("part %+v does not fit at %s", p, level)
			}
		}
	}
}

func TestZonePartsTileAndFit(t *testing.T) {
	// Fixed seed. Exercise a range of widths and force crossings of the
	// antimeridian and both polar limits, in addition to arbitrary boxes.
	rng := rand.New(rand.NewPCG(56, 1))
	boxes := []Box{{-180, -90, 180, 90}}
	for i := range 40 {
		w := rng.Float64()*360 - 180
		e := rng.Float64()*360 - 180
		s := rng.Float64()*180 - 90
		n := rng.Float64()*180 - 90
		s, n = min(s, n), max(s, n)
		switch i % 4 {
		case 0:
			w, e = 175+rng.Float64()*5, -180+rng.Float64()*5
		case 1:
			s, n = 83-rng.Float64(), 84+rng.Float64()*6
		case 2:
			s, n = -80-rng.Float64()*10, -80+rng.Float64()
		}
		boxes = append(boxes, Box{w, s, e, n})
	}
	for _, b := range boxes {
		parts := ZoneParts(b)
		if len(parts) == 0 {
			t.Fatalf("no parts for %+v", b)
		}
		checkPartsTile(t, b, parts)
		checkPartsFit(t, parts)
	}
	if got := len(ZoneParts(boxes[0])); got != len(Zones()) {
		t.Errorf("whole world split into %d parts, want %d", got, len(Zones()))
	}
}

// Walk the resulting rectangles in unwrapped longitude order. Consecutive
// rectangles must share their exact edge and successive bands must span the
// original longitude range. This catches gaps, overlaps and ordering errors.
func checkPartsTile(t *testing.T, b Box, parts []Box) {
	t.Helper()
	east := b.East
	if b.West > east {
		east += 360
	}
	lat := b.South
	i := 0
	for i < len(parts) {
		north := parts[i].North
		if north <= lat || north > b.North ||
			(north != b.North && north != UTMSouth && north != UTMNorth) ||
			(lat < UTMSouth && UTMSouth < north) || (lat < UTMNorth && UTMNorth < north) {
			t.Fatalf("box %+v: invalid latitude band %.17g .. %.17g", b, lat, north)
		}
		polar := north <= UTMSouth || lat >= UTMNorth
		lon := b.West
		for i < len(parts) && parts[i].South == lat {
			p := parts[i]
			i++
			if p.North != north || p.West < -180 || p.East > 180 || p.West >= p.East {
				t.Fatalf("box %+v: invalid part %+v", b, p)
			}
			w, e := p.West, p.East
			if b.West > b.East && w < b.West {
				w, e = w+360, e+360
			}
			if w != lon || e > east {
				t.Fatalf("box %+v: part %+v does not continue longitude %.17g", b, p, lon)
			}
			if e != east && p.East != 180 && (polar || math.Mod(p.East, 6) != 0) {
				t.Fatalf("box %+v: unexpected internal cut %+v", b, p)
			}
			if !polar {
				for edge := -174.0; edge < 180; edge += 6 {
					if p.West < edge && edge < p.East {
						t.Fatalf("box %+v: part %+v crosses strip edge %g", b, p, edge)
					}
				}
			}
			lon = e
		}
		if lon != east {
			t.Fatalf("box %+v: band ends at %.17g, want %.17g", b, lon, east)
		}
		lat = north
	}
	if lat != b.North {
		t.Fatalf("box %+v: parts finish at %.17g, want %.17g", b, lat, b.North)
	}
}
