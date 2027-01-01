// Package job is the update service's job format and what the Worker does
// with a job. It has no Workers code, so it runs and is tested natively; the
// Worker in the parent directory gives it R2 storage and a queue.
//
// A job is one queue message, as JSON:
//
//	{"id": "2026-12-16-a", "update": {"layer": "surface",
//	  "source": {"icechunk": {"prefix": "sources/patch-1", "variable": "dem"}}}}
//
// Its id goes in its commit, so a job delivered twice commits once.
package job

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sync/atomic"

	"github.com/solomonsealed/geozarr-go/icechunksrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/internal/foreign"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
)

// ErrInvalid means a job can't run as written. Running it again won't help.
var ErrInvalid = errors.New("job: invalid")

// A Job is one queue message. Exactly one of Layer and Update is set.
type Job struct {
	// ID names the job: letters, digits, dot, dash and underscore, at most
	// 128 bytes. It is also the key of the job's log record.
	ID     string  `json:"id"`
	Layer  *Layer  `json:"layer,omitempty"`
	Update *Update `json:"update,omitempty"`
}

// A Layer job creates a layer, and the grid first if the storage holds none.
// If the layer exists, it does nothing.
type Layer struct {
	Name     string `json:"name"`
	DataType string `json:"data_type"`
	// Fill is the stored value meaning no data. Integer types need one.
	Fill          *float64       `json:"fill,omitempty"`
	ScaleFactor   float64        `json:"scale_factor,omitempty"`
	AddOffset     float64        `json:"add_offset,omitempty"`
	Units         string         `json:"units,omitempty"`
	LongName      string         `json:"long_name,omitempty"`
	Native        string         `json:"native"` // a level: 1m, 10m, 25m, 50m, 100m …
	Aggregate     string         `json:"aggregate,omitempty"`
	VerticalDatum string         `json:"vertical_datum,omitempty"`
	Dims          []utmdb.Dim    `json:"dims,omitempty"`
	SpatialChunk  uint64         `json:"spatial_chunk,omitempty"`
	Zones         []string       `json:"zones,omitempty"` // 01 … 60, upsn, upss
	Provenance    map[string]any `json:"provenance,omitempty"`
}

// An Update job applies one source to one variable of a layer, as one commit.
type Update struct {
	Layer    string   `json:"layer"`
	Variable string   `json:"variable,omitempty"`
	At       []uint64 `json:"at,omitempty"`
	Source   Source   `json:"source"`
	// Merge combines a stored value with the source's: replace (the
	// default), add, min or max. A cell with no stored value takes the
	// source's.
	Merge       string `json:"merge,omitempty"`
	AssumeFrame string `json:"assume_frame,omitempty"`
}

// A Source is exactly one of its fields.
type Source struct {
	Plane    *Plane    `json:"plane,omitempty"`
	Icechunk *Icechunk `json:"icechunk,omitempty"`
}

// A Plane is a source computed at each cell centre: Value + PerLon × lon +
// PerLat × lat, over Box. It is exact, for testing the service.
type Plane struct {
	Box      [4]float64 `json:"box"` // west, south, east, north
	Value    float64    `json:"value"`
	PerLon   float64    `json:"per_lon,omitempty"`
	PerLat   float64    `json:"per_lat,omitempty"`
	Vertical string     `json:"vertical_datum,omitempty"`
}

// Icechunk is a variable of a dataset in an Icechunk repository in the
// service's bucket, read with geozarr-go.
type Icechunk struct {
	// Prefix is the repository's prefix in the bucket.
	Prefix string `json:"prefix"`
	// Ref is a branch, a tag or a snapshot id: main if empty.
	Ref string `json:"ref,omitempty"`
	// Path is the dataset's group: the root if empty.
	Path     string `json:"path,omitempty"`
	Variable string `json:"variable"`
	// At gives the index along each dimension that isn't spatial.
	At map[string]uint64 `json:"at,omitempty"`
	// Kernel is bilinear (the default), nearest or mode.
	Kernel string   `json:"kernel,omitempty"`
	NoData *float64 `json:"nodata,omitempty"`
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Parse reads a job from JSON and validates it. It refuses a field that it
// doesn't know, such as a misspelt one: the job wouldn't do what was written.
func Parse(b []byte) (*Job, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var j Job
	if err := d.Decode(&j); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: more than one JSON value", ErrInvalid)
	}
	if err := j.Validate(); err != nil {
		return nil, err
	}
	return &j, nil
}

// Validate checks what can be checked without opening anything.
func (j *Job) Validate() error {
	if !idPattern.MatchString(j.ID) || j.ID == "." || j.ID == ".." {
		return fmt.Errorf("%w: id %q: use 1 to 128 letters, digits, dots, dashes and underscores", ErrInvalid, j.ID)
	}
	switch {
	case (j.Layer == nil) == (j.Update == nil):
		return fmt.Errorf("%w: %s: give exactly one of layer and update", ErrInvalid, j.ID)
	case j.Layer != nil:
		_, err := j.Layer.layer()
		return err
	}
	u := j.Update
	if u.Layer == "" {
		return fmt.Errorf("%w: %s: the update names no layer", ErrInvalid, j.ID)
	}
	if _, err := mergeFunc(u.Merge); err != nil {
		return err
	}
	switch s := u.Source; {
	case (s.Plane == nil) == (s.Icechunk == nil):
		return fmt.Errorf("%w: %s: give exactly one source", ErrInvalid, j.ID)
	case s.Icechunk != nil:
		if s.Icechunk.Prefix == "" || s.Icechunk.Variable == "" {
			return fmt.Errorf("%w: %s: an icechunk source needs a prefix and a variable", ErrInvalid, j.ID)
		}
		if _, err := kernel(s.Icechunk.Kernel); err != nil {
			return err
		}
	}
	return nil
}

// layer returns the utmdb layer the job describes.
func (l *Layer) layer() (utmdb.Layer, error) {
	native, err := space.ParseLevel(l.Native)
	if err != nil {
		return utmdb.Layer{}, fmt.Errorf("%w: layer %q: %v", ErrInvalid, l.Name, err)
	}
	out := utmdb.Layer{
		Name: l.Name, DataType: l.DataType, ScaleFactor: l.ScaleFactor, AddOffset: l.AddOffset,
		Units: l.Units, LongName: l.LongName, Native: native, Aggregate: utmdb.Aggregate(l.Aggregate),
		VerticalDatum: l.VerticalDatum, Dims: l.Dims, SpatialChunk: l.SpatialChunk, Provenance: l.Provenance,
	}
	for _, s := range l.Zones {
		z, err := space.ParseZone(s)
		if err != nil {
			return utmdb.Layer{}, fmt.Errorf("%w: layer %q: %v", ErrInvalid, l.Name, err)
		}
		out.Zones = append(out.Zones, z)
	}
	if l.Fill != nil {
		if out.Fill, err = fillValue(l.DataType, *l.Fill); err != nil {
			return utmdb.Layer{}, fmt.Errorf("%w: layer %q: %v", ErrInvalid, l.Name, err)
		}
	}
	return out, nil
}

// fillValue converts a fill value to its data type's Go type, which
// utmdb.Layer.Fill wants, refusing one the type can't hold exactly.
func fillValue(dataType string, v float64) (any, error) {
	exact := func(w any, back float64) (any, error) {
		if back != v && !(math.IsNaN(v) && math.IsNaN(back)) {
			return nil, fmt.Errorf("fill %v isn't a %s", v, dataType)
		}
		return w, nil
	}
	// A conversion past a type's range gives what the platform gives. For the
	// 64-bit types that can convert back to v: on js/wasm, where the Worker
	// runs, int64(2^63) is 2^63 - 1, which is 2^63 as a float64. Their bounds
	// are powers of two, which a float64 holds exactly.
	switch {
	case dataType == "int64" && !(v >= -0x1p63 && v < 0x1p63),
		dataType == "uint64" && !(v >= 0 && v < 0x1p64):
		return nil, fmt.Errorf("fill %v isn't a %s", v, dataType)
	}
	switch dataType {
	case "int8":
		return exact(int8(v), float64(int8(v)))
	case "int16":
		return exact(int16(v), float64(int16(v)))
	case "int32":
		return exact(int32(v), float64(int32(v)))
	case "int64":
		return exact(int64(v), float64(int64(v)))
	case "uint8":
		return exact(uint8(v), float64(uint8(v)))
	case "uint16":
		return exact(uint16(v), float64(uint16(v)))
	case "uint32":
		return exact(uint32(v), float64(uint32(v)))
	case "uint64":
		return exact(uint64(v), float64(uint64(v)))
	case "float32":
		return exact(float32(v), float64(float32(v)))
	case "float64":
		return v, nil
	}
	return nil, fmt.Errorf("data type %q", dataType)
}

func mergeFunc(name string) (func(old, new float64) float64, error) {
	pick := func(f func(a, b float64) float64) func(old, new float64) float64 {
		return func(old, new float64) float64 {
			if math.IsNaN(old) {
				return new
			}
			return f(old, new)
		}
	}
	switch name {
	case "", "replace":
		return nil, nil
	case "add":
		return pick(func(a, b float64) float64 { return a + b }), nil
	case "min":
		return pick(math.Min), nil
	case "max":
		return pick(math.Max), nil
	}
	return nil, fmt.Errorf("%w: merge %q: use replace, add, min or max", ErrInvalid, name)
}

func kernel(name string) (warp.Kernel, error) {
	switch name {
	case "", "bilinear":
		return warp.Bilinear, nil
	case "nearest":
		return warp.Nearest, nil
	case "mode":
		return warp.Mode, nil
	}
	return 0, fmt.Errorf("%w: kernel %q: use bilinear, nearest or mode", ErrInvalid, name)
}

// maxRasterCells is how many cells of a raster a job holds at a time: 16 MB as
// float64. An isolate has 128 MB for everything.
const maxRasterCells = 2 << 20

// Permanent reports whether a job that failed with err would fail again
// however often it ran, so the queue should not retry it.
func Permanent(err error) bool {
	for _, e := range []error{ErrInvalid, utmdb.ErrTooLarge, warp.ErrTooLarge, utmdb.ErrNoLayer, utmdb.ErrInvalidLayer,
		utmdb.ErrFrame, utmdb.ErrZone, utmdb.ErrRange, utmdb.ErrMetadata, utmdb.ErrNotGrid,
		icechunk.ErrRefNotFound} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// A Runner runs jobs against one grid. Run it one job at a time.
type Runner struct {
	// Grid is the storage of the grid's repository.
	Grid storage.Storage
	// Source returns the storage of a source repository at a prefix of the
	// bucket.
	Source func(prefix string) storage.Storage
	// Options open the grid and its sources.
	Options *icechunk.Options
	// MaxChunks limits an update (see utmdb.UpdateOptions.MaxChunks).
	MaxChunks int
	// Service names what ran the job in its commit's metadata.
	Service string

	db atomic.Pointer[utmdb.DB] // the grid, once a request has opened it
}

// An Outcome is what a job did.
type Outcome struct {
	// Snapshot is the job's commit, empty if it changed nothing.
	Snapshot string `json:"snapshot,omitempty"`
	// Chunks counts the chunks written per zone.
	Chunks map[string]int `json:"chunks,omitempty"`
	// AlreadyApplied reports that an earlier delivery had done it.
	AlreadyApplied bool `json:"already_applied,omitempty"`
}

// Run runs a job.
func (r *Runner) Run(ctx context.Context, j *Job) (*Outcome, error) {
	if err := j.Validate(); err != nil {
		return nil, err
	}
	if j.Layer != nil {
		return r.createLayer(ctx, j.Layer)
	}
	db, err := r.open(ctx, false)
	if err != nil {
		return nil, err
	}
	u := j.Update
	src, desc, err := r.source(ctx, u.Source)
	if err != nil {
		return nil, err
	}
	merge, _ := mergeFunc(u.Merge)
	res, err := db.Update(ctx, &utmdb.UpdateOptions{
		Job:       j.ID,
		MaxChunks: r.MaxChunks,
		Metadata:  map[string]any{"utm:source": desc, "utm:service": r.Service},
	}, utmdb.Patch{Layer: u.Layer, Variable: u.Variable, At: u.At, Source: src, Merge: merge, AssumeFrame: u.AssumeFrame})
	if err != nil {
		return nil, err
	}
	out := &Outcome{AlreadyApplied: res.AlreadyApplied, Chunks: map[string]int{}}
	if res.Snapshot != (icechunk.SnapshotID{}) {
		out.Snapshot = res.Snapshot.String()
	}
	for z, n := range res.Chunks {
		out.Chunks[z.String()] = n
	}
	return out, nil
}

// Cell returns the stored value of a layer's cell holding a point, at the
// tip of the grid's branch, and that snapshot. NaN means no value.
func (r *Runner) Cell(ctx context.Context, layer string, lon, lat float64) (float64, string, error) {
	db, err := r.open(ctx, false)
	if err != nil {
		return 0, "", err
	}
	s, err := db.Repository().ReadonlySession(ctx, icechunk.AtBranch(db.Branch))
	if err != nil {
		return 0, "", err
	}
	rd, err := db.Reader(ctx, icechunk.AtSnapshot(s.SnapshotID()))
	if err != nil {
		return 0, "", err
	}
	ps, err := rd.Read(ctx, layer, space.Box{West: lon, South: lat, East: lon, North: lat}, 0, nil)
	if err != nil {
		return 0, "", err
	}
	if len(ps) != 1 || len(ps[0].Float64s()) != 1 {
		return 0, "", fmt.Errorf("%w: %d pieces for a point", ErrInvalid, len(ps))
	}
	return ps[0].Float64s()[0], s.SnapshotID().String(), nil
}

// open opens the grid, keeping it for later jobs, and creates it if create
// is set and the storage holds no repository.
//
// Requests that come before the grid is open each open it, and go on with the
// one that was ready first. They can't wait for each other: a Worker's request
// that waits for another one's I/O never gets an answer (see cfworker.Serve).
func (r *Runner) open(ctx context.Context, create bool) (*utmdb.DB, error) {
	if db := r.db.Load(); db != nil {
		return db, nil
	}
	db, err := utmdb.Open(ctx, r.Grid, r.Options)
	if errors.Is(err, icechunk.ErrRepositoryNotFound) {
		if !create {
			return nil, fmt.Errorf("%w: there is no grid yet: a layer job creates it", ErrInvalid)
		}
		db, err = utmdb.Create(ctx, r.Grid, r.Options)
	}
	if err != nil {
		return nil, err
	}
	r.db.CompareAndSwap(nil, db)
	return r.db.Load(), nil
}

func (r *Runner) createLayer(ctx context.Context, l *Layer) (*Outcome, error) {
	spec, err := l.layer()
	if err != nil {
		return nil, err
	}
	db, err := r.open(ctx, true)
	if err != nil {
		return nil, err
	}
	s, err := db.Repository().ReadonlySession(ctx, icechunk.AtBranch(db.Branch))
	if err != nil {
		return nil, err
	}
	if _, err := s.Node("/layers/" + l.Name); err == nil {
		return &Outcome{AlreadyApplied: true}, nil
	}
	if err := db.CreateLayer(ctx, spec); err != nil {
		return nil, err
	}
	return &Outcome{}, nil
}

// source opens a job's source, and describes it for the commit's metadata.
func (r *Runner) source(ctx context.Context, s Source) (utmdb.Source, string, error) {
	if p := s.Plane; p != nil {
		f := source.Func{
			Box:      space.Box{West: p.Box[0], South: p.Box[1], East: p.Box[2], North: p.Box[3]},
			At:       func(lon, lat float64) (float64, bool) { return p.Value + p.PerLon*lon + p.PerLat*lat, true },
			Vertical: p.Vertical,
		}
		return f, "plane", nil
	}
	ic := s.Icechunk
	if r.Source == nil {
		return nil, "", fmt.Errorf("%w: this service reads no icechunk sources", ErrInvalid)
	}
	repo, err := icechunk.Open(ctx, r.Source(ic.Prefix), r.Options)
	if errors.Is(err, icechunk.ErrRepositoryNotFound) {
		return nil, "", fmt.Errorf("%w: no repository at %q", ErrInvalid, ic.Prefix)
	}
	if err != nil {
		return nil, "", err
	}
	ref := ic.Ref
	if ref == "" {
		ref = "main"
	}
	sess, err := session(ctx, repo, ref)
	if err != nil {
		return nil, "", err
	}
	if err := foreign.Grid62(sess); err != nil {
		return nil, "", fmt.Errorf("%w: source %q: %w", ErrInvalid, ic.Prefix, err)
	}
	ds, err := icechunksrc.Open(ctx, sess, ic.Path)
	if err != nil {
		return nil, "", err
	}
	k, _ := kernel(ic.Kernel)
	raster, err := source.NewRaster(ctx, ds, ic.Variable, &source.RasterOptions{At: ic.At, Kernel: k, NoData: ic.NoData, MaxCells: maxRasterCells})
	if err != nil {
		return nil, "", err
	}
	// The snapshot, not the ref, so the commit says exactly what was read.
	return raster, fmt.Sprintf("icechunk:%s@%s:%s", ic.Prefix, sess.SnapshotID(), ic.Variable), nil
}

// session resolves ref as a branch, then a tag, then a snapshot id.
func session(ctx context.Context, repo *icechunk.Repository, ref string) (*icechunk.Session, error) {
	s, err := repo.ReadonlySession(ctx, icechunk.AtBranch(ref))
	if !errors.Is(err, icechunk.ErrRefNotFound) {
		return s, err
	}
	s, err = repo.ReadonlySession(ctx, icechunk.AtTag(ref))
	if !errors.Is(err, icechunk.ErrRefNotFound) {
		return s, err
	}
	if id, perr := icechunk.ParseSnapshotID(ref); perr == nil {
		return repo.ReadonlySession(ctx, icechunk.AtSnapshot(id))
	}
	return nil, err
}
