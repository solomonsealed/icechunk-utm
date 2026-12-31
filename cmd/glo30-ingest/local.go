package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source/glo30"
	"github.com/solomonsealed/icechunk-utm/space"
	zarr "github.com/solomonsealed/zarr-go"
)

const (
	repoFile = "repo"    // Icechunk replaces it to commit
	chunkDir = "chunks/" // most of the files, and nearly all of the bytes
	maxSyncs = 16        // chunks on their way to the disk at once
)

// localBudget counts every repository file, including abandoned objects on
// resume. A Put reserves the whole new file before the local writer creates
// its temporary copy, even when replacing an existing object.
//
// A later run skips the zones that repo names, so repo may only name what a
// power cut can't take away. Before repo is replaced, every file put earlier
// is on the disk, and so are the directories that hold their names.
type localBudget struct {
	*storage.Local
	root    string
	mu      sync.Mutex
	sizes   map[string]int64
	bytes   int64
	caps    limits
	dirs    map[string]bool // every directory, true if it has names to sync
	dirSize int64           // of the directory of chunks, when it last grew
	synced  chan error      // results of the chunk syncs in the background
	syncing int             // how many of those are still to be received
	failed  error           // the write that failed, after which nothing is written
}

func openBudget(path string, caps limits) (*localBudget, error) {
	b := &localBudget{Local: storage.NewLocal(path), root: path, sizes: map[string]int64{}, caps: caps,
		dirs: map[string]bool{}, synced: make(chan error, maxSyncs)}
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			b.dirs[p] = true // an earlier run may have stopped before it synced them
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("repository contains a non-regular file: %s", p)
		}
		key, err := filepath.Rel(path, p)
		if err != nil {
			return err
		}
		if st.Size() > caps.OutputBytes-b.bytes || len(b.sizes) >= caps.Objects {
			return fmt.Errorf("existing repository exceeds its byte or object cap")
		}
		b.sizes[filepath.ToSlash(key)] = st.Size()
		b.bytes += st.Size()
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Icechunk's local conditional writer may create its zero-byte lock file.
	// Reserve an object for it, including on platforms where it is transient.
	if _, ok := b.sizes[".icechunk-go.lock"]; !ok {
		if len(b.sizes) >= caps.Objects {
			return nil, fmt.Errorf("repository has no room for its lock file")
		}
		b.sizes[".icechunk-go.lock"] = 0
	}
	return b, nil
}

func (b *localBudget) Put(ctx context.Context, key string, data []byte, opts *storage.PutOptions) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if b.failed != nil {
		return "", b.failed
	}
	if int64(len(data)) > b.caps.OutputBytes-b.bytes || len(b.sizes) >= b.caps.Objects {
		return "", fmt.Errorf("repository byte or object cap would be exceeded writing %s", key)
	}
	version, err := b.write(ctx, key, data, opts)
	if err != nil {
		// The system reports a write that the disk refused only once. Another
		// sync would succeed without the data, so there must not be one.
		if !errors.Is(err, storage.ErrPreconditionFailed) {
			b.failed = err
		}
		return "", err
	}
	b.bytes += int64(len(data)) - b.sizes[key]
	b.sizes[key] = int64(len(data))
	return version, nil
}

// write is Local.Put with the syncs that let repo name the file. The caller
// holds the lock.
func (b *localBudget) write(ctx context.Context, key string, data []byte, opts *storage.PutOptions) (string, error) {
	if strings.HasPrefix(key, chunkDir) {
		// Nobody misses a chunk until repo names it. So the disk takes the
		// chunks in the background, and the workers don't wait for each one.
		version, err := b.Local.Put(ctx, key, data, opts)
		if err != nil {
			return "", err
		}
		file := b.file(key)
		dir := filepath.Dir(file)
		b.named(dir)
		st, err := os.Stat(dir)
		if err != nil {
			return "", err
		}
		// On exFAT a file's sync writes the clusters of its directory, but not
		// the directory's size. If a power cut leaves the two at odds, Linux
		// makes the disk read-only at the next new file.
		grown := st.Size()-b.dirSize >= 4096
		if grown {
			b.dirSize = st.Size()
		}
		b.syncing++
		go func() {
			var err error
			if grown {
				err = syncDir(dir)
			}
			b.synced <- errors.Join(err, syncPath(file))
		}()
		return version, b.receive(maxSyncs - 1)
	}
	if key != repoFile {
		return b.replace(ctx, key, data, opts)
	}
	if err := b.flush(); err != nil {
		return "", err
	}
	version, err := b.replace(ctx, key, data, opts)
	if err != nil {
		return "", err
	}
	return version, b.flush()
}

// replace is Local.Put for the files that a later run reads. Each is on the
// disk before it gets its name, so that run finds all of it or nothing.
func (b *localBudget) replace(ctx context.Context, key string, data []byte, opts *storage.PutOptions) (string, error) {
	if opts != nil && (opts.IfMatch != "" || opts.IfNotExists) {
		unlock, err := lockWriters(b.root)
		if err != nil {
			return "", err
		}
		defer unlock()
		_, current, err := b.GetVersion(ctx, key)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return "", err
		}
		if opts.IfNotExists && err == nil || opts.IfMatch != "" && opts.IfMatch != current {
			return "", fmt.Errorf("%w: %s", storage.ErrPreconditionFailed, key)
		}
	}
	next := path.Join(path.Dir(key), ".tmp-"+rand.Text())
	version, err := b.Local.Put(ctx, next, data, nil)
	if err != nil {
		return "", err
	}
	if err := syncPath(b.file(next)); err != nil {
		return "", err
	}
	b.named(filepath.Dir(b.file(key)))
	return version, os.Rename(b.file(next), b.file(key))
}

func (b *localBudget) file(key string) string {
	return filepath.Join(b.root, filepath.FromSlash(key))
}

// named notes a new name in dir, and dir's own name if dir is new.
func (b *localBudget) named(dir string) {
	if _, known := b.dirs[dir]; !known {
		b.named(filepath.Dir(dir))
	}
	b.dirs[dir] = true
}

// flush returns once every file that was put is on the disk with its name.
func (b *localBudget) flush() error {
	if err := b.receive(0); err != nil {
		return err
	}
	for dir, changed := range b.dirs {
		if changed {
			if err := syncDir(dir); err != nil {
				return err
			}
			b.dirs[dir] = false
		}
	}
	return nil
}

// receive waits until at most n chunks are on their way to the disk.
func (b *localBudget) receive(n int) error {
	var err error
	for ; b.syncing > n; b.syncing-- {
		err = errors.Join(err, <-b.synced)
	}
	return err
}

// syncPath writes a file to the disk. Windows wants it open for writing.
func syncPath(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(syncFile(f), f.Close())
}

// syncFile writes an open file, or the names in an open directory, to the
// disk. Tests replace it to see what a power cut would leave.
var syncFile = (*os.File).Sync

// restoreRepo repairs what a power cut during a commit can do on exFAT. That
// file system replaces a file in two steps, so there may be no repo or two of
// them, and which of two a program finds can change with the next mount.
// Icechunk copies repo to overwritten/ before each commit. Going back to the
// newest copy undoes only the commit that was cut off.
func (b *localBudget) restoreRepo(ctx context.Context) error {
	entries, err := os.ReadDir(b.root)
	if err != nil {
		return err
	}
	repos := 0
	for _, e := range entries {
		if e.Name() == repoFile {
			repos++
		}
	}
	if repos == 1 {
		return nil
	}
	newest := ""
	for key := range b.sizes {
		// The names count down, so the newest copy sorts first.
		if strings.HasPrefix(key, "overwritten/repo.") && (newest == "" || key < newest) {
			newest = key
		}
	}
	if newest == "" {
		return nil // a new repository
	}
	data, err := b.Get(ctx, newest, nil)
	if err != nil {
		return err
	}
	for range repos {
		aside := ".tmp-" + rand.Text()
		if err := os.Rename(b.file(repoFile), b.file(aside)); err != nil {
			return err
		}
		b.sizes[aside] = 0 // its bytes are counted already
	}
	delete(b.sizes, repoFile)
	_, err = b.Put(ctx, repoFile, data, nil)
	return err
}

func (b *localBudget) Delete(ctx context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.Local.Delete(ctx, key); err != nil {
		return err
	}
	b.bytes -= b.sizes[key]
	delete(b.sizes, key)
	return nil
}

// claimLocal accepts a new directory or a directory already owned by exactly
// this approved plan. The exclusive directory lock covers the entire run;
// a second executor cannot race the file budget or snapshot checks.
func claimLocal(path string, lock []byte, caps limits) (*localBudget, func() error, error) {
	return claimRepository(path, lock, caps, false)
}

func claimRepository(path string, lock []byte, caps limits, full bool) (*localBudget, func() error, error) {
	if int64(len(lock)) > caps.OutputBytes || caps.Objects < 3 || full && caps.Objects < 4 {
		return nil, nil, fmt.Errorf("repository cap cannot hold the plan and bookkeeping")
	}
	if path == "" || strings.Contains(path, "://") {
		return nil, nil, fmt.Errorf("output must be an explicit local repository directory")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	marker := filepath.Join(path, planFile)
	st, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.Mkdir(path, 0700); err != nil {
			return nil, nil, err
		}
		f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil, nil, err
		}
		_, writeErr := f.Write(lock)
		if err := errors.Join(writeErr, syncFile(f), f.Close(), syncDir(filepath.Dir(path))); err != nil {
			return nil, nil, err
		}
	case err != nil:
		return nil, nil, err
	case !st.IsDir():
		return nil, nil, fmt.Errorf("output must be a real directory, not a file or symlink")
	default:
		st, err := os.Lstat(marker)
		if err != nil || !st.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("existing directory is not owned by this ingest plan")
		}
		prior, err := readFile(marker, maxPlan)
		if err != nil || !bytes.Equal(prior, lock) {
			return nil, nil, fmt.Errorf("existing repository has a different ingest plan")
		}
		// Older versions of this command left it to the system when their files
		// reached the disk, and the last ones may still be in memory.
		syncSystem()
	}
	var release func() error
	if full {
		release, err = lockFullRun(path)
	} else {
		release, err = lockDirectory(path)
	}
	if err != nil {
		return nil, nil, err
	}
	b, err := openBudget(path, caps)
	if err != nil {
		return nil, nil, errors.Join(err, release())
	}
	// A run that stops early may still have chunks on their way to the disk.
	return b, func() error { return errors.Join(b.receive(0), release()) }, nil
}

func lockDirectory(path string) (func() error, error) {
	active := filepath.Join(path, ".glo30-active")
	if err := os.Mkdir(active, 0700); err != nil {
		return nil, fmt.Errorf("cannot claim ingest directory (active or interrupted executor): %w", err)
	}
	return func() error { return os.Remove(active) }, nil
}

func (b *localBudget) usage() (int64, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bytes, len(b.sizes)
}

func (b *localBudget) onlyBookkeeping() bool {
	for key := range b.sizes {
		if key != planFile && key != ".icechunk-go.lock" && key != fullLockFile {
			return false
		}
	}
	return true
}

func ingestTag(hash string) string   { return "ingest/" + sourceName + "/" + hash }
func overviewTag(hash string) string { return "overview/" + sourceName + "/" + hash }

// history tracks exactly what this single-plan repository has committed.
// The layer's initial commit is followed by one native commit per zone and
// either the sample pyramid commit or the full plan's per-zone checkpoints.
// Reject unrelated branch activity before any resume writes. A completed
// all-nodata sample ingest may need no overview commit.
type history struct {
	layer         bool
	completed     map[space.Zone]int
	overviewZones map[space.Zone]bool
	layerID       icechunk.SnapshotID
	native        icechunk.SnapshotID
	final         icechunk.SnapshotID
	nativeTag     bool
	finalTag      bool
	overviewed    bool
}

func inspectHistory(ctx context.Context, db *utmdb.DB, p *ingestPlan, hash string) (history, error) {
	r := db.Repository()
	h := history{completed: map[space.Zone]int{}, overviewZones: map[space.Zone]bool{}}
	maxCommits := len(p.Zones) + 4
	if p.Full != nil {
		maxCommits += len(p.Zones)
	}
	branches, err := r.ListBranches(ctx)
	if err != nil || !slices.Equal(branches, []string{"main"}) {
		return h, fmt.Errorf("repository must have only the main branch: %v (%v)", branches, err)
	}
	var log []icechunk.SnapshotInfo
	for si, err := range r.Ancestry(ctx, icechunk.AtBranch("main")) {
		if err != nil {
			return h, err
		}
		log = append(log, si)
		if len(log) > maxCommits {
			return h, fmt.Errorf("repository has commits outside the locked ingest")
		}
	}
	slices.Reverse(log)
	if len(log) < 2 || log[0].ID != icechunk.InitialSnapshotID || log[1].Message != "create grid" {
		return h, fmt.Errorf("repository has unexpected initialization history")
	}
	if len(log) > 2 {
		if log[2].Message != "create layer "+layerName {
			return h, fmt.Errorf("repository has an unexpected layer creation commit")
		}
		h.layer = true
		h.layerID = log[2].ID
		h.native = log[2].ID
		for _, si := range log[3:] {
			if len(h.completed) < len(p.Zones) {
				// Maintain the established compact native commit metadata.
				// The canonical message identifies the zone and chunk count;
				// the layer state independently verifies both and the lock.
				zone, chunks, err := zoneChunkMessage(si.Message, fmt.Sprintf("ingest %s into %s, zone ", sourceName, layerName))
				_, duplicate := h.completed[zone]
				if err != nil || !slices.Contains(p.Zones, zone) || duplicate ||
					(p.Full == nil && zone != p.Zones[len(h.completed)]) ||
					si.Metadata["utm:ingest"] != sourceName || si.Metadata["utm:lock"] != hash {
					return h, fmt.Errorf("unexpected or duplicate native zone commit %s", si.ID)
				}
				h.native = si.ID
				h.completed[zone] = chunks
				continue
			}
			if h.overviewed || si.Metadata["utm:overviews_of"] != layerName || si.Metadata["utm:overviews_base"] != h.native.String() {
				return h, fmt.Errorf("unexpected commit %s after the native ingest", si.ID)
			}
			if p.Full == nil {
				h.overviewed = true
				continue
			}
			if si.Metadata["utm:overviews_since"] != h.layerID.String() {
				return h, fmt.Errorf("overview checkpoint %s has a different layer baseline", si.ID)
			}
			if si.Metadata["utm:overviews_complete"] == hash {
				if len(h.overviewZones) != len(p.Zones) || si.Metadata["utm:overviews_zone"] != nil || si.Message != "complete overviews of "+layerName {
					return h, fmt.Errorf("overview completion precedes zone checkpoints")
				}
				h.overviewed = true
				continue
			}
			name, _ := si.Metadata["utm:overviews_zone"].(string)
			zone, _, err := zoneChunkMessage(si.Message, "overviews of "+layerName+", zone ")
			if err != nil || zone.String() != name || !slices.Contains(p.Zones, zone) || h.overviewZones[zone] || si.Metadata["utm:overviews_complete"] != nil {
				return h, fmt.Errorf("unexpected or duplicate overview zone in %s", si.ID)
			}
			h.overviewZones[zone] = true
		}
	}
	h.final = log[len(log)-1].ID
	tags, err := r.ListTags(ctx)
	if err != nil {
		return h, err
	}
	for _, tag := range tags {
		id, err := r.LookupTag(ctx, tag)
		if err != nil {
			return h, err
		}
		switch tag {
		case ingestTag(hash):
			h.nativeTag = len(h.completed) == len(p.Zones) && id == h.native
			if !h.nativeTag {
				return h, fmt.Errorf("native tag does not mark the locked ingest")
			}
		case overviewTag(hash):
			h.finalTag = len(h.completed) == len(p.Zones) && id == h.final && (p.Full == nil || h.overviewed)
			if !h.finalTag {
				return h, fmt.Errorf("overview tag does not mark the locked ingest")
			}
		default:
			return h, fmt.Errorf("unexpected tag %q in local ingest repository", tag)
		}
	}
	if (h.finalTag || h.overviewed || len(h.overviewZones) != 0) && !h.nativeTag {
		return h, fmt.Errorf("overview exists without the native ingest tag")
	}
	if h.layer {
		if err := checkLayer(ctx, db, p, hash, h.completed); err != nil {
			return h, err
		}
	}
	return h, nil
}

// Both ingest and overview transactions use the canonical "<prefix><zone>:
// <count> chunks" format. A zone ID or count with a different spelling is
// rejected so checkpoint recognition agrees with the actual commit writers.
func zoneChunkMessage(message, prefix string) (space.Zone, int, error) {
	rest, ok := strings.CutPrefix(message, prefix)
	name, count, separated := strings.Cut(rest, ": ")
	count, suffixed := strings.CutSuffix(count, " chunks")
	chunks, countErr := strconv.Atoi(count)
	zone, zoneErr := space.ParseZone(name)
	if !ok || !separated || !suffixed || countErr != nil || chunks < 0 || strconv.Itoa(chunks) != count ||
		zoneErr != nil || zone.String() != name {
		return 0, 0, fmt.Errorf("invalid zone checkpoint message %q", message)
	}
	return zone, chunks, nil
}

// checkLayer verifies the layout and recorded per-zone state before any
// additional writes. The commit history check also rules out intervening
// updates by other clients of this dedicated local repository.
func checkLayer(ctx context.Context, db *utmdb.DB, p *ingestPlan, hash string, completed map[space.Zone]int) error {
	s, err := db.Repository().ReadonlySession(ctx, icechunk.AtBranch("main"))
	if err != nil {
		return err
	}
	attrs, err := s.Attributes("/layers/" + layerName)
	if err != nil {
		return err
	}
	zones := make([]string, len(p.layerZones()))
	for i, z := range p.layerZones() {
		zones[i] = z.String()
	}
	want := map[string]any{
		"name": layerName, "native": "25m", "vertical_datum": "EGM2008", "spatial_chunk": p.chunkCells(),
		"zones": zones, "variables": []map[string]any{{"name": layerName, "data_type": "float32", "units": "m", "aggregate": "mean"}},
		"provenance": map[string]any{"glo30_plan_sha256": hash},
	}
	actual, err := json.Marshal(attrs["utm:layer"])
	if err != nil {
		return err
	}
	expected, _ := json.Marshal(want)
	if !bytes.Equal(actual, expected) {
		return fmt.Errorf("existing layer metadata differs from the locked plan")
	}
	for _, z := range p.layerZones() {
		path := fmt.Sprintf("/%s/%s", z, layerName)
		attrs, err := s.Attributes(path)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(attrs["utm:ingest"])
		if err != nil {
			return err
		}
		var states map[string]struct {
			Lock     string   `json:"lock"`
			Variable string   `json:"variable"`
			At       []uint64 `json:"at"`
			Chunks   int      `json:"chunks"`
		}
		if err := json.Unmarshal(raw, &states); err != nil {
			return err
		}
		state := states[sourceName]
		chunks, done := completed[z]
		if (!done && len(states) != 0) || (done && (len(states) != 1 || state.Lock != hash || state.Variable != layerName || len(state.At) != 0 || state.Chunks != chunks)) {
			return fmt.Errorf("zone %s state differs from the locked ingest history", z)
		}
		for _, lv := range append([]space.Level{space.M25}, space.M25.Overviews()...) {
			n, err := s.Node(fmt.Sprintf("%s/%s/%s", path, lv, layerName))
			if err != nil {
				return err
			}
			meta, err := zarr.ParseMetadata(n.ZarrMetadata)
			rows, cols := (space.Layout{Zone: z, Level: lv}).Shape()
			if err != nil || meta.DataType.String() != "float32" || !slices.Equal(meta.Shape, []uint64{rows, cols}) ||
				!slices.Equal(meta.ChunkShape, []uint64{p.chunkCells(), p.chunkCells()}) || string(meta.FillValue) != `"NaN"` ||
				meta.Attributes["units"] != "m" || len(meta.Codecs) != 2 || meta.Codecs[0].Name != "bytes" || meta.Codecs[1].Name != "blosc" {
				return fmt.Errorf("existing array layout differs from the locked plan: %s/%s", path, lv)
			}
			var cfg struct {
				Name    string `json:"cname"`
				Level   int    `json:"clevel"`
				Shuffle string `json:"shuffle"`
			}
			if err := json.Unmarshal(meta.Codecs[1].Configuration, &cfg); err != nil || cfg.Name != "zstd" || cfg.Level != 5 || cfg.Shuffle != "shuffle" {
				return fmt.Errorf("existing array compressor differs from the locked plan: %s/%s", path, lv)
			}
		}
	}
	return nil
}

func lockedLayer(p *ingestPlan, hash string) utmdb.Layer {
	return utmdb.Layer{Name: layerName, DataType: "float32", Units: "m", Native: space.M25,
		SpatialChunk: p.chunkCells(), VerticalDatum: "EGM2008", Zones: p.layerZones(),
		Aggregate: utmdb.Mean, Compressors: []zarr.CodecSpec{zarr.Blosc("zstd", 5, "shuffle")},
		Provenance: map[string]any{"glo30_plan_sha256": hash}}
}

type ingestProgress struct {
	Snapshots map[string]string `json:"snapshots"`
	Chunks    map[string]int    `json:"chunks"`
	Skipped   zoneIDs           `json:"skipped"`
	Tag       string            `json:"tag,omitempty"`
	Tagged    string            `json:"tagged,omitempty"`
}

type overviewProgress struct {
	Snapshot string         `json:"snapshot,omitempty"`
	Chunks   map[string]int `json:"chunks"`
}

func namedChunks(chunks map[space.Zone]int) map[string]int {
	out := make(map[string]int, len(chunks))
	for z, count := range chunks {
		out[z.String()] = count
	}
	return out
}

func nativeProgress(res *utmdb.IngestResult) *ingestProgress {
	if res == nil {
		return nil
	}
	p := &ingestProgress{Snapshots: make(map[string]string, len(res.Snapshots)), Chunks: namedChunks(res.Chunks), Skipped: res.Skipped, Tag: res.Tag}
	for z, id := range res.Snapshots {
		p.Snapshots[z.String()] = id.String()
	}
	if res.Tag != "" {
		p.Tagged = res.Tagged.String()
	}
	return p
}

type runResult struct {
	LocalSource       *glo30.LocalStats `json:"local_source,omitempty"`
	Remote            *remoteUsage      `json:"remote,omitempty"`
	PlanSHA256        string            `json:"plan_sha256"`
	Ingest            *ingestProgress   `json:"ingest,omitempty"`
	Overview          *overviewProgress `json:"overview,omitempty"`
	NativeTag         string            `json:"native_tag,omitempty"`
	FinalTag          string            `json:"overview_tag,omitempty"`
	NativeSnapshot    string            `json:"native_snapshot,omitempty"`
	FinalSnapshot     string            `json:"overview_snapshot,omitempty"`
	RepositoryBytes   int64             `json:"repository_bytes"`
	RepositoryObjects int               `json:"repository_objects_reserved"`
}

func executeLocal(ctx context.Context, path string, p *ingestPlan, lock []byte, src utmdb.Source) (*runResult, error) {
	return executePlan(ctx, path, p, lock, src, nil)
}

func executePlan(ctx context.Context, path string, p *ingestPlan, lock []byte, src utmdb.Source, progress *jobProgress) (result *runResult, err error) {
	if len(lock) > maxPlan {
		return nil, fmt.Errorf("approved plan exceeds %d bytes", maxPlan)
	}
	var approved ingestPlan
	if err := decodeJSON(lock, &approved); err != nil {
		return nil, err
	}
	if err := exactPlan(p, &approved); err != nil {
		return nil, err
	}
	actual, err := replan(ctx, src, p)
	if err != nil {
		return nil, err
	}
	if err := exactPlan(p, actual); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	progress.stage("repository_preflight")
	st, release, err := claimRepository(path, lock, p.Limits, p.Full != nil)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, release()) }()
	if err := st.restoreRepo(ctx); err != nil {
		return nil, err
	}
	progress.repository(st)
	hash := digest(lock)
	result = &runResult{PlanSHA256: hash}
	defer func() {
		if result != nil {
			result.RepositoryBytes, result.RepositoryObjects = st.usage()
		}
	}()
	db, err := utmdb.Open(ctx, st, nil)
	if errors.Is(err, icechunk.ErrRepositoryNotFound) {
		// An empty owned directory is safe to initialize, and so is one whose
		// repository Create was interrupted in making. A partial or foreign
		// repository is left intact for inspection instead of recreated.
		if _, unfinished := st.sizes["repo"]; !unfinished && !st.onlyBookkeeping() {
			return result, fmt.Errorf("owned directory contains an incomplete or unrecognized repository")
		}
		db, err = utmdb.Create(ctx, st, nil)
	}
	if err != nil {
		return result, err
	}
	h, err := inspectHistory(ctx, db, p, hash)
	if err != nil {
		return result, err
	}
	old, err := st.Get(ctx, utmdb.LockKey(sourceName, hash), nil)
	switch {
	case err == nil:
		if !bytes.Equal(old, lock) {
			return result, fmt.Errorf("stored source lock differs from the approved plan")
		}
	case errors.Is(err, storage.ErrNotFound):
		if len(h.completed) != 0 {
			return result, fmt.Errorf("completed zone has no stored source lock: %w", err)
		}
	default:
		return result, err
	}
	progress.resume(h)
	if !h.layer {
		if err := db.CreateLayer(ctx, lockedLayer(p, hash)); err != nil {
			return result, err
		}
	}
	if !h.finalTag {
		if p.Full == nil || !h.nativeTag {
			progress.stage("native_ingest")
			opts := &utmdb.IngestOptions{Source: sourceName, Lock: lock, Zones: p.Zones, Tag: ingestTag(hash)}
			if p.Full != nil {
				opts.ZoneConcurrency = p.Full.Local.ZoneConcurrency
				opts.Concurrency = p.Full.Local.ChunkConcurrency
				if progress != nil {
					opts.Progress = progress.native
				}
			}
			native, err := db.Ingest(ctx, utmdb.Patch{Layer: layerName, Source: src}, opts)
			result.Ingest = nativeProgress(native)
			if err != nil {
				return result, err
			}
		}
		if p.Full != nil {
			progress.stage("overview_rebuild")
			h, err = inspectHistory(ctx, db, p, hash)
			if err != nil {
				return result, err
			}
			result.Overview, err = rebuildGlobalOverviews(ctx, db, p, hash, h, progress)
			if err != nil {
				return result, err
			}
		} else if !h.overviewed {
			overviews, err := db.RebuildOverviews(ctx, layerName, nil)
			if err != nil {
				return result, err
			}
			result.Overview = &overviewProgress{Chunks: namedChunks(overviews.Chunks)}
			if overviews.Snapshot != (icechunk.SnapshotID{}) {
				result.Overview.Snapshot = overviews.Snapshot.String()
			}
		}

		tip, err := db.Repository().LookupBranch(ctx, "main")
		if err != nil {
			return result, err
		}
		if err := db.Repository().CreateTag(ctx, overviewTag(hash), tip); err != nil {
			return result, err
		}
	}
	h, err = inspectHistory(ctx, db, p, hash)
	if err != nil {
		return result, err
	}
	if !h.nativeTag || !h.finalTag {
		return result, fmt.Errorf("finished ingest tags could not be verified")
	}
	result.NativeTag, result.FinalTag = ingestTag(hash), overviewTag(hash)
	result.NativeSnapshot, result.FinalSnapshot = h.native.String(), h.final.String()
	progress.stage("complete")
	return result, nil
}
