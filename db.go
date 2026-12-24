// Package utmdb makes the whole world one grid you can read and update.
//
// A raster, a point cloud or a function lands anywhere on Earth on a fixed
// metric grid in the right UTM or UPS zones, as one atomic Icechunk commit.
// Every zone stays an ordinary Zarr v3 hierarchy in its own projected CRS, so
// xarray, rioxarray and GDAL read a zone without custom code.
//
//	db, err := utmdb.Create(ctx, storage.NewLocal("./world"), nil)
//	err = db.CreateLayer(ctx, utmdb.Layer{Name: "elevation", DataType: "int32",
//		Fill: int32(math.MinInt32), ScaleFactor: 0.01, Units: "m", Native: space.M25})
//	res, err := db.Update(ctx, nil, utmdb.Patch{Layer: "elevation", Source: src})
//	err = db.RebuildOverviews(ctx, "elevation", nil)
//	r, err := db.Reader(ctx, icechunk.AtBranch("main"))
//	pieces, err := r.Read(ctx, "elevation", box, space.M25, nil)
package utmdb

import (
	"context"
	"errors"
	"fmt"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/internal/foreign"
	"github.com/solomonsealed/icechunk-utm/space"
)

// Errors callers can test for with errors.Is.
var (
	// ErrNotGrid means a repository holds no grid, or one of another version
	// or of Grid62.
	ErrNotGrid = errors.New("utmdb: not a grid of this version")
	// ErrNoLayer means a layer, variable or level doesn't exist.
	ErrNoLayer = errors.New("utmdb: no such layer")
	// ErrInvalidLayer means a layer can't be created as described.
	ErrInvalidLayer = errors.New("utmdb: invalid layer")
	// ErrFrame means a source isn't in its layer's frame.
	ErrFrame = errors.New("utmdb: source is in another frame")
	// ErrZone means a source has cells in a zone its layer doesn't use.
	ErrZone = errors.New("utmdb: zone isn't in the layer")
	// ErrRange means a value doesn't fit its variable's data type.
	ErrRange = errors.New("utmdb: value out of range")
	// ErrMetadata means commit metadata is too large. It would stay in the
	// repository's repo object, which every commit rewrites.
	ErrMetadata = errors.New("utmdb: commit metadata too large")
	// ErrTooLarge means a read would hold too many cells, or an update would
	// cover more chunks than UpdateOptions.MaxChunks.
	ErrTooLarge = errors.New("utmdb: too large")
)

// A DB is a grid in an Icechunk repository. It is safe for concurrent use.
type DB struct {
	repo *icechunk.Repository
	// Branch is the branch writes go to, main unless changed.
	Branch string
}

const gridAttr = "utm:grid"

// DefaultSplitting is the manifest splitting Create stores. Each manifest of
// an array covers at most 64 × 64 chunks of y and x: 64 km squares at 1 m,
// 4,096 chunk references (about 80 KB) a band. Leading dimensions such as band
// are not split. A commit then rewrites only the squares it touched, where
// without splitting it would rewrite every chunk reference of each array it
// changed.
//
// A grid created before Create stored these rules has none. Give it them with
// db.Repository().SetManifestSplitting, and re-split it at once with
// RewriteManifests, or array by array as later commits touch them.
func DefaultSplitting() []icechunk.SplitRule {
	return []icechunk.SplitRule{{
		Arrays: icechunk.AnyArray(),
		Dims: []icechunk.DimSplit{
			{Dim: icechunk.DimensionName("^y$"), NumChunks: 64},
			{Dim: icechunk.DimensionName("^x$"), NumChunks: 64},
		},
	}}
}

// Create makes a new grid: the root's description of it, and a group per zone.
// The repository stores DefaultSplitting as its manifest splitting.
func Create(ctx context.Context, st storage.Storage, opts *icechunk.Options) (*DB, error) {
	repo, err := icechunk.CreateWithConfig(ctx, st, opts, &icechunk.RepositoryConfig{ManifestSplitting: DefaultSplitting()})
	if err != nil {
		return nil, err
	}
	s, err := repo.WritableSession(ctx, "main")
	if err != nil {
		return nil, err
	}
	var ladder []string
	for _, l := range space.Levels() {
		ladder = append(ladder, l.String())
	}
	attrs := map[string]any{gridAttr: map[string]any{
		"version":   space.GridVersion,
		"ladder":    ladder,
		"chunk":     space.ChunkCells,
		"overlap_m": space.OverlapM,
		"frame":     space.FrameName,
		"epoch":     space.Epoch,
	}}
	if err := s.CreateGroup(ctx, "/", attrs); err != nil {
		return nil, err
	}
	if err := s.CreateGroup(ctx, "/layers", nil); err != nil {
		return nil, err
	}
	for _, z := range space.Zones() {
		if err := s.CreateGroup(ctx, "/"+z.String(), zoneAttrs(z)); err != nil {
			return nil, err
		}
	}
	if _, err := s.Commit(ctx, "create grid", nil); err != nil {
		return nil, err
	}
	return &DB{repo: repo, Branch: "main"}, nil
}

// Open opens an existing grid.
func Open(ctx context.Context, st storage.Storage, opts *icechunk.Options) (*DB, error) {
	repo, err := icechunk.Open(ctx, st, opts)
	if err != nil {
		return nil, err
	}
	s, err := repo.ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		return nil, err
	}
	if err := checkGrid(s); err != nil {
		return nil, err
	}
	return &DB{repo: repo, Branch: "main"}, nil
}

func checkGrid(s *icechunk.Session) error {
	if err := foreign.Grid62(s); err != nil {
		return fmt.Errorf("%w: %w", ErrNotGrid, err)
	}
	attrs, err := s.Attributes("/")
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotGrid, err)
	}
	g, ok := attrs[gridAttr].(map[string]any)
	if !ok {
		return fmt.Errorf("%w: no %s attribute", ErrNotGrid, gridAttr)
	}
	if v, ok := toFloat(g["version"]); !ok || v != space.GridVersion {
		return fmt.Errorf("%w: version %v", ErrNotGrid, g["version"])
	}
	return nil
}

// Repository returns the underlying repository.
func (db *DB) Repository() *icechunk.Repository { return db.repo }
