package space

import (
	"fmt"
	"slices"
)

// A Level is a cell size on the ladder, held in decimetres so grid arithmetic
// stays integer. Each size divides 100 km or is a whole multiple of it.
type Level uint32

// The ladder.
const (
	CM10 Level = 1
	CM50 Level = 5
	M1   Level = 10
	M2   Level = 20
	M5   Level = 50
	M10  Level = 100
	M20  Level = 200
	M25  Level = 250
	M50  Level = 500
	M100 Level = 1000
	M200 Level = 2000
	M500 Level = 5000
	KM1  Level = 10000
)

var (
	ladder = []Level{CM10, CM50, M1, M2, M5, M10, M20, M25, M50, M100, M200, M500, KM1}
	// chain is the overview chain. Each step is a whole factor, 2 or 5.
	chain = []Level{CM10, CM50, M1, M5, M10, M50, M100, M500, KM1}
)

// Levels returns the ladder, finest first.
func Levels() []Level { return slices.Clone(ladder) }

// Cell returns the cell size in metres.
func (l Level) Cell() float64 { return float64(l) / 10 }

// String returns a path-safe name: 10cm, 1m, 25m, 1km.
func (l Level) String() string {
	switch {
	case l < M1:
		return fmt.Sprintf("%dcm", uint32(l)*10)
	case l == KM1:
		return "1km"
	}
	return fmt.Sprintf("%dm", uint32(l)/10)
}

// ParseLevel returns the level with a name.
func ParseLevel(s string) (Level, error) {
	for _, l := range ladder {
		if l.String() == s {
			return l, nil
		}
	}
	return 0, fmt.Errorf("space: no level %q", s)
}

// Parent returns the next level up the overview chain and the whole factor
// between them. Chain levels step to the next chain level. Off-chain levels
// (2, 20, 25, 200 m) join the chain at its first whole multiple of them. The
// last level has no parent.
func (l Level) Parent() (Level, int, bool) {
	for _, p := range chain {
		if p > l && p%l == 0 {
			return p, int(p / l), true
		}
	}
	return 0, 0, false
}

// Overviews returns every level above l on the chain, finest first.
func (l Level) Overviews() []Level {
	var out []Level
	for p, _, ok := l.Parent(); ok; p, _, ok = p.Parent() {
		out = append(out, p)
	}
	return out
}

// NativeFor returns the level a source is stored at: the largest size not
// coarser than its spacing, so a layer never loses detail and is never
// upsampled further than the ladder forces.
func NativeFor(spacing float64) Level {
	best := ladder[0]
	for _, l := range ladder {
		if l.Cell() <= spacing+1e-9 {
			best = l
		}
	}
	return best
}
