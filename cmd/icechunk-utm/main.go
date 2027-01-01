// Command icechunk-utm runs the grid's operations from a shell.
//
//	icechunk-utm init      <repo>
//	icechunk-utm layer add <repo> <name> -dtype int32 -fill -2147483648 -scale 0.01 -units m -native 25m
//	icechunk-utm update    <repo> <layer> -src <zarr or icechunk> -var dem -job 2026-11-02-a
//	icechunk-utm overviews <repo> <layer> [-since ref] [-concurrency n]
//	icechunk-utm locate    <lon> <lat>
//	icechunk-utm read      <repo> <layer> -bbox west,south,east,north -level 25m -o piece.zarr
//	icechunk-utm export    <repo> <layer> -bbox west,south,east,north -level 25m -o window.tif
//	icechunk-utm log       <repo>
//
// A repository, and update's -src, is a local path, or a file://, http(s)://,
// s3://bucket/prefix, gs://bucket/prefix or r2://bucket/prefix URL, as
// icechunk-go's CLI takes them: S3-style URLs sign with AWS_ACCESS_KEY_ID,
// AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN, and s3:// goes to AWS_REGION
// and AWS_ENDPOINT_URL. r2:// needs R2_ACCOUNT_ID. Without keys, requests
// are anonymous. A ref is a branch, a tag or a snapshot id. Flags can come
// before or after the arguments. "icechunk-utm <command> -h" lists a
// command's flags.
//
// update reads any variable geozarr-go can open, in a Zarr store or an
// Icechunk repository. COG and COPC sources come once the library has them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/solomonsealed/geotiff-go/cog"
	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/geozarr-go/icechunksrc"
	icechunk "github.com/solomonsealed/icechunk-go"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/export"
	"github.com/solomonsealed/icechunk-utm/internal/foreign"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
	"github.com/solomonsealed/icechunk-utm/warp"
	zarr "github.com/solomonsealed/zarr-go"
)

const usage = `usage: icechunk-utm <command> [arguments] [flags]

  init       <repo>                  create a grid
  layer add  <repo> <name>           create a layer
  update     <repo> <layer>          write a source into a layer, as one commit
  overviews  <repo> <layer>          rebuild a layer's overviews
  locate     <lon> <lat>             a point's zone, cell, chunk and 100 km square at every level
  read       <repo> <layer>          write a box's cells to a new Zarr store
  export     <repo> <layer>          write a box of one zone, with its overviews, as a COG
  log        <repo>                  list commits

"icechunk-utm <command> -h" lists a command's flags.
`

// service names this command in the metadata of its update commits.
const service = "icechunk-utm-cli/0"

// A usageError is a command line that can't run as written. It has been
// printed, with the command's usage.
type usageError struct{ error }

func main() {
	// Ctrl-C lets a command remove what it has begun to write. A second one ends it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	var ue usageError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
	case errors.As(err, &ue):
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "icechunk-utm:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return usageError{errors.New("no command")}
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "init":
		return initGrid(ctx, args, stderr)
	case "layer":
		if len(args) == 0 || args[0] != "add" {
			fmt.Fprintln(stderr, "usage: icechunk-utm layer add <repo> <name> [flags]")
			return usageError{errors.New("layer: want add")}
		}
		return addLayer(ctx, args[1:], stderr)
	case "update":
		return update(ctx, args, stdout, stderr)
	case "overviews":
		return overviews(ctx, args, stdout, stderr)
	case "locate":
		return locate(args, stdout, stderr)
	case "read":
		return read(ctx, args, stdout, stderr)
	case "export":
		return exportCOG(ctx, args, stdout, stderr)
	case "log":
		return history(ctx, args, stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	}
	fmt.Fprintf(stderr, "icechunk-utm: unknown command %q\n%s", cmd, usage)
	return usageError{fmt.Errorf("unknown command %q", cmd)}
}

// newFlags returns a command's flag set, whose usage shows synopsis.
func newFlags(name, synopsis string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: icechunk-utm %s %s\n", name, synopsis)
		fs.PrintDefaults()
	}
	return fs
}

// parse parses a command's flags wherever they fall among its n arguments,
// since the commands are written with the arguments first. An argument that
// reads as a number, such as a western longitude, is an argument, not a flag.
func parse(fs *flag.FlagSet, args []string, n int) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		a := args[0]
		if a == "--" {
			pos = append(pos, args[1:]...)
			break
		}
		if _, err := strconv.ParseFloat(a, 64); err == nil || !strings.HasPrefix(a, "-") || a == "-" {
			pos, args = append(pos, a), args[1:]
			continue
		}
		k := 1 // the flag, and its value if that is the next argument
		name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if f := fs.Lookup(name); f != nil && !hasValue && !isBool(f) {
			k = min(2, len(args))
		}
		if err := fs.Parse(args[:k]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usageError{err}
		}
		args = args[k:]
	}
	if len(pos) != n {
		err := fmt.Errorf("want %d arguments, got %d", n, len(pos))
		fmt.Fprintln(fs.Output(), err)
		fs.Usage()
		return nil, usageError{err}
	}
	return pos, nil
}

func isBool(f *flag.Flag) bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

// required reports a flag left empty as a usage error.
func required(fs *flag.FlagSet, names ...string) error {
	for _, name := range names {
		if fs.Lookup(name).Value.String() == "" {
			err := fmt.Errorf("-%s is required", name)
			fmt.Fprintln(fs.Output(), err)
			fs.Usage()
			return usageError{err}
		}
	}
	return nil
}

func openDB(ctx context.Context, loc string) (*utmdb.DB, error) {
	st, err := openStorage(loc)
	if err != nil {
		return nil, err
	}
	return utmdb.Open(ctx, st, nil)
}

// version resolves a ref, as a branch, then a tag, then a snapshot id, to the
// snapshot it names now.
func version(ctx context.Context, repo *icechunk.Repository, ref string) (icechunk.Version, error) {
	for _, v := range []icechunk.Version{icechunk.AtBranch(ref), icechunk.AtTag(ref)} {
		s, err := repo.ReadonlySession(ctx, v)
		if err == nil {
			return icechunk.AtSnapshot(s.SnapshotID()), nil
		}
		if !errors.Is(err, icechunk.ErrRefNotFound) {
			return icechunk.Version{}, err
		}
	}
	id, err := icechunk.ParseSnapshotID(ref)
	if err != nil {
		return icechunk.Version{}, fmt.Errorf("%q is no branch, tag or snapshot id", ref)
	}
	return icechunk.AtSnapshot(id), nil
}

func initGrid(ctx context.Context, args []string, stderr io.Writer) error {
	fs := newFlags("init", "<repo>", stderr)
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	st, err := openStorage(pos[0])
	if err != nil {
		return err
	}
	_, err = utmdb.Create(ctx, st, nil)
	return err
}

func levelNames() string {
	var names []string
	for _, l := range space.Levels() {
		names = append(names, l.String())
	}
	return strings.Join(names, ", ")
}

func addLayer(ctx context.Context, args []string, stderr io.Writer) error {
	fs := newFlags("layer add", "<repo> <name> -dtype T -native L [flags]", stderr)
	dtype := fs.String("dtype", "", "data type: int8 … int64, uint8 … uint64, float32 or float64")
	fill := fs.String("fill", "", "the stored value meaning no data: integers need one, floats default to NaN")
	scale := fs.Float64("scale", 0, "CF scale_factor")
	offset := fs.Float64("offset", 0, "CF add_offset")
	units := fs.String("units", "", "units")
	longName := fs.String("long-name", "", "long name")
	native := fs.String("native", "", "the finest level: "+levelNames())
	aggregate := fs.String("aggregate", "mean", "how overviews are computed: mean, mode or sum")
	vertical := fs.String("vertical", "", "the vertical datum sources must declare, for heights, such as EGM2008")
	zones := fs.String("zones", "", "the only zones the layer uses, such as 10,11: all if empty")
	pos, err := parse(fs, args, 2)
	if err != nil {
		return err
	}
	if err := required(fs, "dtype", "native"); err != nil {
		return err
	}
	l := utmdb.Layer{
		Name: pos[1], DataType: *dtype, ScaleFactor: *scale, AddOffset: *offset, Units: *units,
		LongName: *longName, Aggregate: utmdb.Aggregate(*aggregate), VerticalDatum: *vertical,
	}
	if l.Native, err = space.ParseLevel(*native); err != nil {
		return err
	}
	if l.Fill, err = fillValue(*dtype, *fill); err != nil {
		return err
	}
	if *zones != "" {
		for _, id := range strings.Split(*zones, ",") {
			z, err := space.ParseZone(strings.TrimSpace(id))
			if err != nil {
				return err
			}
			l.Zones = append(l.Zones, z)
		}
	}
	db, err := openDB(ctx, pos[0])
	if err != nil {
		return err
	}
	return db.CreateLayer(ctx, l)
}

// fillValue parses a fill value as its data type's Go type, which
// utmdb.Layer.Fill takes.
func fillValue(dtype, s string) (any, error) {
	if s == "" {
		return nil, nil
	}
	dt, err := zarr.ParseDataType(dtype)
	if err != nil {
		return nil, err
	}
	bad := fmt.Errorf("-fill %s isn't a %s", s, dtype)
	switch dt.Kind {
	case zarr.KindInt:
		n, err := strconv.ParseInt(s, 10, 8*dt.Size)
		if err != nil {
			return nil, bad
		}
		switch dt.Size {
		case 1:
			return int8(n), nil
		case 2:
			return int16(n), nil
		case 4:
			return int32(n), nil
		}
		return n, nil
	case zarr.KindUint:
		n, err := strconv.ParseUint(s, 10, 8*dt.Size)
		if err != nil {
			return nil, bad
		}
		switch dt.Size {
		case 1:
			return uint8(n), nil
		case 2:
			return uint16(n), nil
		case 4:
			return uint32(n), nil
		}
		return n, nil
	case zarr.KindFloat:
		f, err := strconv.ParseFloat(s, 8*dt.Size)
		if err != nil {
			return nil, bad
		}
		if dt.Size == 4 {
			return float32(f), nil
		}
		return f, nil
	}
	return nil, fmt.Errorf("-fill for data type %s", dtype)
}

// indexFlag is -index dim=i, repeated.
type indexFlag map[string]uint64

func (f indexFlag) String() string { return fmt.Sprint(map[string]uint64(f)) }

func (f indexFlag) Set(s string) error {
	dim, i, ok := strings.Cut(s, "=")
	n, err := strconv.ParseUint(i, 10, 64)
	if !ok || dim == "" || err != nil {
		return fmt.Errorf("want dim=index, got %q", s)
	}
	f[dim] = n
	return nil
}

func update(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("update", "<repo> <layer> -src <zarr or icechunk> -var V [flags]", stderr)
	src := fs.String("src", "", "the source: a Zarr store or an Icechunk repository")
	variable := fs.String("var", "", "the source's variable")
	group := fs.String("group", "", "the group holding the source's dataset: the root if empty")
	srcRef := fs.String("src-ref", "main", "an Icechunk source's branch, tag or snapshot")
	index := indexFlag{}
	fs.Var(index, "index", "the index along a source dimension that isn't spatial, as `dim=i`, such as band=0: repeatable")
	crs := fs.String("crs", "", "the source's CRS, such as EPSG:4326, if it has none or the wrong one")
	nodata := fs.String("nodata", "", "a source value meaning no data, besides NaN")
	kernel := fs.String("kernel", "bilinear", "how cells are sampled: bilinear, nearest or mode")
	vertical := fs.String("vertical", "", "the vertical datum that the source's heights are in, which must be the layer's, as update can't shift heights")
	assume := fs.String("assume-frame", "", "write a source in another frame as it is, without a shift, for this reason, which goes in the commit")
	merge := fs.String("merge", "replace", "how a source value meets a stored one: replace, add, min or max")
	job := fs.String("job", "", "the job id: an update whose job committed before writes nothing")
	message := fs.String("m", "", "the commit message")
	maxChunks := fs.Int("max-chunks", 0, "fail if the update covers more chunks than this")
	concurrency := fs.Int("concurrency", 1, "chunks worked on at once")
	pos, err := parse(fs, args, 2)
	if err != nil {
		return err
	}
	if err := required(fs, "src", "var"); err != nil {
		return err
	}
	opts := &source.RasterOptions{At: index, Cache: source.NewBlockCache(256 << 20)}
	if opts.Kernel, err = kernelOf(*kernel); err != nil {
		return err
	}
	if *crs != "" {
		if opts.CRS, err = geozarr.ParseCRS(*crs); err != nil {
			return err
		}
	}
	if *nodata != "" {
		v, err := strconv.ParseFloat(*nodata, 64)
		if err != nil {
			return fmt.Errorf("-nodata %s isn't a number", *nodata)
		}
		opts.NoData = &v
	}
	if *vertical != "" { // the files don't always say, and the CRS gives the rest
		opts.Frame = &space.Frame{Vertical: *vertical}
	}
	mergeFn, err := mergeOf(*merge)
	if err != nil {
		return err
	}
	db, err := openDB(ctx, pos[0])
	if err != nil {
		return err
	}
	s, desc, err := openSource(ctx, *src, *group, *srcRef, *variable, opts)
	if err != nil {
		return fmt.Errorf("-src %s: %w", *src, err)
	}
	res, err := db.Update(ctx, &utmdb.UpdateOptions{
		Job: *job, Message: *message, MaxChunks: *maxChunks, Concurrency: *concurrency,
		Metadata: map[string]any{"utm:source": desc, "utm:service": service},
	}, utmdb.Patch{Layer: pos[1], Source: s, Merge: mergeFn, AssumeFrame: *assume})
	if errors.Is(err, utmdb.ErrFrame) {
		return fmt.Errorf("%w (-vertical names the datum of the source's heights, but update can't shift them to another; -assume-frame writes the source as it is, without a shift)", err)
	}
	if err != nil {
		return err
	}
	return printResult(stdout, res)
}

// openSource opens a variable of an Icechunk repository or, failing that, a
// Zarr store, and describes it for the commit's metadata.
func openSource(ctx context.Context, loc, group, ref, variable string, opts *source.RasterOptions) (utmdb.Source, string, error) {
	st, err := openStorage(loc)
	if err != nil {
		return nil, "", err
	}
	repo, err := icechunk.Open(ctx, st, nil)
	if err == nil {
		v, err := version(ctx, repo, ref)
		if err != nil {
			return nil, "", err
		}
		s, err := repo.ReadonlySession(ctx, v)
		if err != nil {
			return nil, "", err
		}
		if err := foreign.Grid62(s); err != nil {
			return nil, "", err
		}
		ds, err := icechunksrc.Open(ctx, s, group)
		if err != nil {
			return nil, "", err
		}
		r, err := source.NewRaster(ctx, ds, variable, opts)
		// The snapshot, not the ref, so the commit says exactly what was read.
		return r, fmt.Sprintf("icechunk:%s@%s:%s", loc, s.SnapshotID(), variable), err
	}
	if !errors.Is(err, icechunk.ErrRepositoryNotFound) {
		return nil, "", err
	}
	store, err := openStore(loc)
	if err != nil {
		return nil, "", err
	}
	ds, err := geozarr.Open(ctx, geozarr.StoreSource(store), group)
	if err != nil {
		return nil, "", err
	}
	r, err := source.NewRaster(ctx, ds, variable, opts)
	return r, fmt.Sprintf("zarr:%s:%s", loc, variable), err
}

func kernelOf(name string) (warp.Kernel, error) {
	switch name {
	case "bilinear":
		return warp.Bilinear, nil
	case "nearest":
		return warp.Nearest, nil
	case "mode":
		return warp.Mode, nil
	}
	return 0, fmt.Errorf("-kernel %q: use bilinear, nearest or mode", name)
}

// mergeOf returns a merge by name. A cell with no stored value takes the
// source's.
func mergeOf(name string) (func(old, new float64) float64, error) {
	pick := func(f func(a, b float64) float64) func(old, new float64) float64 {
		return func(old, new float64) float64 {
			if math.IsNaN(old) {
				return new
			}
			return f(old, new)
		}
	}
	switch name {
	case "replace":
		return nil, nil
	case "add":
		return pick(func(a, b float64) float64 { return a + b }), nil
	case "min":
		return pick(math.Min), nil
	case "max":
		return pick(math.Max), nil
	}
	return nil, fmt.Errorf("-merge %q: use replace, add, min or max", name)
}

// printResult prints a commit's snapshot and the chunks it wrote per zone.
func printResult(w io.Writer, res *utmdb.Result) error {
	if res.Snapshot == (icechunk.SnapshotID{}) {
		return nil
	}
	if res.AlreadyApplied {
		_, err := fmt.Fprintf(w, "%s already applied\n", res.Snapshot)
		return err
	}
	fmt.Fprintln(w, res.Snapshot)
	zones := make([]space.Zone, 0, len(res.Chunks))
	for z := range res.Chunks {
		zones = append(zones, z)
	}
	slices.Sort(zones)
	for _, z := range zones {
		if n := res.Chunks[z]; n == 1 {
			fmt.Fprintf(w, "zone %s: 1 chunk\n", z)
		} else {
			fmt.Fprintf(w, "zone %s: %d chunks\n", z, n)
		}
	}
	return nil
}

func overviews(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("overviews", "<repo> <layer> [-since ref] [-concurrency n]", stderr)
	since := fs.String("since", "", "the branch, tag or snapshot whose overviews are current: by default what the layer's last rebuild reflects")
	concurrency := fs.Int("concurrency", 1, "chunks worked on at once")
	pos, err := parse(fs, args, 2)
	if err != nil {
		return err
	}
	db, err := openDB(ctx, pos[0])
	if err != nil {
		return err
	}
	opts := &utmdb.OverviewOptions{Concurrency: *concurrency}
	if *since != "" {
		v, err := version(ctx, db.Repository(), *since)
		if err != nil {
			return err
		}
		opts.Since = &v
	}
	res, err := db.RebuildOverviews(ctx, pos[1], opts)
	if err != nil {
		return err
	}
	return printResult(stdout, res)
}

func locate(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("locate", "<lon> <lat>", stderr)
	pos, err := parse(fs, args, 2)
	if err != nil {
		return err
	}
	lon, err1 := strconv.ParseFloat(pos[0], 64)
	lat, err2 := strconv.ParseFloat(pos[1], 64)
	if err1 != nil || err2 != nil || lon < -180 || lon > 180 || lat < -90 || lat > 90 {
		return fmt.Errorf("want a longitude and a latitude in degrees, got %s %s", pos[0], pos[1])
	}
	// The zone the point belongs to, then any whose overlap holds it.
	zones := []space.Zone{space.ZoneOf(lon, lat)}
	for _, z := range space.Zones() {
		if z != zones[0] && z.Holds(lon, lat) {
			zones = append(zones, z)
		}
	}
	for i, z := range zones {
		x, y, err := z.CRS().Forward(lon, lat)
		if err != nil {
			return err
		}
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprintf(stdout, "zone %s  EPSG:%d  x %.2f  y %.2f  square %s\n", z, z.EPSG(), x, y, space.SquareName(z, x, y))
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "level\trow\tcol\tchunk")
		for _, lv := range space.Levels() {
			r, c, ok := space.Layout{Zone: z, Level: lv}.CellOf(x, y)
			if ok {
				fmt.Fprintf(tw, "%s\t%d\t%d\t%d,%d\n", lv, r, c, r/space.ChunkCells, c/space.ChunkCells)
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func read(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("read", "<repo> <layer> -bbox west,south,east,north -o out.zarr [flags]", stderr)
	bbox := fs.String("bbox", "", "the box to read, in degrees: `west,south,east,north`")
	out := fs.String("o", "", "a local Zarr store to write the cells to, a group per zone")
	level := fs.String("level", "", "the level to read: the layer's native level if empty")
	variable := fs.String("var", "", "the variable to read: the layer's own if empty")
	ref := fs.String("ref", "main", "the branch, tag or snapshot to read")
	pos, err := parse(fs, args, 2)
	if err != nil {
		return err
	}
	if err := required(fs, "bbox", "o"); err != nil {
		return err
	}
	box, err := parseBox(*bbox)
	if err != nil {
		return err
	}
	var lv space.Level
	if *level != "" {
		if lv, err = space.ParseLevel(*level); err != nil {
			return err
		}
	}
	db, err := openDB(ctx, pos[0])
	if err != nil {
		return err
	}
	v, err := version(ctx, db.Repository(), *ref)
	if err != nil {
		return err
	}
	r, err := db.Reader(ctx, v)
	if err != nil {
		return err
	}
	pieces, err := r.Read(ctx, pos[1], box, lv, &utmdb.ReadOptions{Variable: *variable})
	if err != nil {
		return err
	}
	if len(pieces) == 0 {
		return fmt.Errorf("layer %q has no zone holding the box", pos[1])
	}
	name := *variable
	if name == "" {
		name = pos[1]
	}
	if err := writePieces(ctx, zarr.NewLocalStore(*out), name, pieces); err != nil {
		return err
	}
	for _, p := range pieces {
		fmt.Fprintf(stdout, "%s/%s  EPSG:%d  %d x %d\n", *out, p.Window.Zone, p.Window.Zone.EPSG(), p.Window.Rows, p.Window.Cols)
	}
	return nil
}

func parseBox(s string) (space.Box, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return space.Box{}, fmt.Errorf("-bbox %s: want west,south,east,north in degrees", s)
	}
	var b [4]float64
	for i, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return space.Box{}, fmt.Errorf("-bbox %s: want west,south,east,north in degrees", s)
		}
		b[i] = v
	}
	return space.Box{West: b[0], South: b[1], East: b[2], North: b[3]}, nil
}

// The declarations of the proj: and spatial: conventions, with the colon in
// their names, as the grid's arrays carry them (SPEC.md): rioxarray matches
// them by name, GDAL by UUID.
var conventions = []any{
	map[string]any{
		"schema_url":  "https://raw.githubusercontent.com/zarr-conventions/geo-proj/refs/tags/v1/schema.json",
		"spec_url":    "https://github.com/zarr-conventions/geo-proj/blob/v1/README.md",
		"uuid":        "f17cb550-5864-4468-aeb7-f3180cfb622f",
		"name":        "proj:",
		"description": "Coordinate reference system information for geospatial data",
	},
	map[string]any{
		"schema_url":  "https://raw.githubusercontent.com/zarr-conventions/spatial/refs/tags/v1/schema.json",
		"spec_url":    "https://github.com/zarr-conventions/spatial/blob/v1/README.md",
		"uuid":        "689b58e2-cf7b-45e0-9fff-9cfc0883d6b4",
		"name":        "spatial:",
		"description": "Spatial coordinate information",
	},
}

// writePieces writes each piece to a group of its own, or none: if it fails, or
// is interrupted, it removes the groups that it has begun, and the store is as
// it was.
func writePieces(ctx context.Context, store *zarr.LocalStore, name string, pieces []*utmdb.Piece) (err error) {
	for _, p := range pieces {
		zone := p.Window.Zone.String()
		if inside, err := store.ListDir(ctx, zone+"/"); err != nil {
			return err
		} else if len(inside) > 0 {
			return fmt.Errorf("%w: %q", zarr.ErrExists, zone)
		}
	}
	const root = "zarr.json" // it lists all groups
	before, had, err := store.Get(ctx, root, zarr.ByteRange{})
	if err != nil {
		return err
	}
	begun := 0
	defer func() {
		if err == nil {
			return
		}
		ctx := context.WithoutCancel(ctx)
		for _, p := range pieces[:begun] {
			err = errors.Join(err, os.RemoveAll(filepath.Join(store.Root(), p.Window.Zone.String())))
		}
		if had {
			err = errors.Join(err, store.Set(ctx, root, before))
			return
		}
		err = errors.Join(err, store.Delete(ctx, root))
		os.Remove(store.Root()) // if nothing else is in it
	}()
	for _, p := range pieces {
		begun++
		if err := writePiece(ctx, store, name, p); err != nil {
			return err
		}
	}
	return nil
}

// writePiece writes a piece's physical values, NaN for no data, as a dataset
// in the group named after its zone: georeferenced with the attributes the
// grid's arrays have, and with x and y coordinates of cell centres, so that
// xarray can select by them.
func writePiece(ctx context.Context, store zarr.WritableStore, name string, p *utmdb.Piece) error {
	g := p.Window.Grid()
	xs, ys := make([]float64, g.Cols), make([]float64, g.Rows)
	for c := range xs {
		xs[c], _ = g.Centre(0, c)
	}
	for r := range ys {
		_, ys[r] = g.Centre(r, 0)
	}
	x, err := zarr.FromSlice([]uint64{uint64(g.Cols)}, xs)
	if err != nil {
		return err
	}
	y, err := zarr.FromSlice([]uint64{uint64(g.Rows)}, ys)
	if err != nil {
		return err
	}
	vals, err := zarr.FromSlice([]uint64{uint64(g.Rows), uint64(g.Cols)}, p.Float64s())
	if err != nil {
		return err
	}
	t := g.Transform
	west, north := t[2], t[5]
	east, south := west+t[0]*float64(g.Cols), north+t[4]*float64(g.Rows)
	attrs := geozarr.NewAttrs(
		"zarr_conventions", conventions,
		"proj:code", fmt.Sprintf("EPSG:%d", p.Window.Zone.EPSG()),
		"spatial:dimensions", []any{"y", "x"},
		"spatial:transform_type", "affine",
		"spatial:transform", []any{t[0], t[1], t[2], t[3], t[4], t[5]},
		"spatial:shape", []any{int64(g.Rows), int64(g.Cols)},
		"spatial:bbox", []any{west, south, east, north},
		"spatial:registration", "pixel",
	)
	ds := &geozarr.DatasetSpec{Variables: []*geozarr.VariableSpec{
		{Name: "x", Dims: []string{"x"}, Data: &geozarr.Data{Values: x}},
		{Name: "y", Dims: []string{"y"}, Data: &geozarr.Data{Values: y}},
		{Name: name, Dims: []string{"y", "x"}, Data: &geozarr.Data{Values: vals}, Attrs: attrs},
	}}
	return geozarr.Write(ctx, store, p.Window.Zone.String(), ds, nil)
}

func exportCOG(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("export", "<repo> <layer> -bbox west,south,east,north -level L -o out.tif [flags]", stderr)
	bbox := fs.String("bbox", "", "the box to export, in degrees, which one zone must hold: `west,south,east,north`")
	level := fs.String("level", "", "the file's full resolution: a level of the layer")
	out := fs.String("o", "", "the new GeoTIFF file")
	align := fs.String("align", "1km", "grow the box's window to whole cells of this level, so the file has overviews up to it: none if empty")
	variable := fs.String("var", "", "the variable to export: the layer's own if empty")
	ref := fs.String("ref", "main", "the branch, tag or snapshot to export")
	pos, err := parse(fs, args, 2)
	if err != nil {
		return err
	}
	if err := required(fs, "bbox", "level", "o"); err != nil {
		return err
	}
	box, err := parseBox(*bbox)
	if err != nil {
		return err
	}
	lv, err := space.ParseLevel(*level)
	if err != nil {
		return err
	}
	w, ok := space.Fit(box, lv)
	if !ok {
		return fmt.Errorf("-bbox %s: no one zone holds the box: export it a zone at a time", *bbox)
	}
	if *align != "" {
		to, err := space.ParseLevel(*align)
		if err != nil {
			return err
		}
		w = export.Align(w, to)
	}
	db, err := openDB(ctx, pos[0])
	if err != nil {
		return err
	}
	v, err := version(ctx, db.Repository(), *ref)
	if err != nil {
		return err
	}
	r, err := db.Reader(ctx, v)
	if err != nil {
		return err
	}
	src, err := export.New(ctx, r, pos[1], w, &export.Options{Variable: *variable})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	err = cog.Write(ctx, cog.NewFileOutput(f), src.Spec(), src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(*out)
		return err
	}
	levels := make([]string, 1+len(src.Levels())) // full resolution, then the overviews
	for i := range levels {
		levels[i] = src.Window(i).Level.String()
	}
	_, err = fmt.Fprintf(stdout, "%s  EPSG:%d  %d x %d  %s\n", *out, src.Spec().EPSG, w.Rows, w.Cols, strings.Join(levels, " "))
	return err
}

func history(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("log", "<repo> [-ref R] [-n N]", stderr)
	ref := fs.String("ref", "main", "the branch, tag or snapshot to start from")
	n := fs.Int("n", 0, "the most commits to list: all if 0")
	pos, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	db, err := openDB(ctx, pos[0])
	if err != nil {
		return err
	}
	v, err := version(ctx, db.Repository(), *ref)
	if err != nil {
		return err
	}
	i := 0
	for si, err := range db.Repository().Ancestry(ctx, v) {
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s  %s  %s\n", si.ID, si.FlushedAt.UTC().Format(time.RFC3339), si.Message)
		md := maps.Clone(si.Metadata)
		delete(md, "__icechunk") // Icechunk's own bookkeeping
		if len(md) > 0 {
			b, err := json.Marshal(md)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "    %s\n", b)
		}
		if i++; *n > 0 && i >= *n {
			break
		}
	}
	return nil
}
