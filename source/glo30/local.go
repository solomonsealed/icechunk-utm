package glo30

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/solomonsealed/geozarr-go/cogsrc"
	"github.com/solomonsealed/icechunk-utm/source"
	zarr "github.com/solomonsealed/zarr-go"
)

// LocalOptions bounds local-file ingest. Zero takes the same sampling
// defaults as Options. MaxOpenFiles additionally bounds all concurrently
// open TIFF descriptors, including during streaming SHA-256 verification.
// The cumulative budgets are optional (zero means unlimited) and reserve
// bytes/reads before the actual file I/O, including failed attempts. Only a
// verification whose caller gives up doesn't count, as another caller may have
// to begin it again.
type LocalOptions struct {
	MaxTilesPerWindow int // default 512
	MaxWindows        int // default 2
	CacheTiles        int // default 32, metadata only
	MaxOpenFiles      int // default 4
	MaxVerifyBytes    uint64
	MaxRangeReads     uint64
	MaxRangeBytes     uint64
	// BlockBytes is Options.BlockBytes.
	BlockBytes int64
}

// LocalStats reports this router's verification and range-read work.
// VerifiedTiles and VerifiedBytes count successful, unique SHA-256 checks.
// VerifyBytes counts reserved bytes for hashing, including failed attempts
// that weren't canceled.
// RangeReads and RangeBytes count reserved read operations and bytes. Each
// ordinary out-of-range EOF response consumes no actual read budget. A
// verified tile that is hashed again counts as one range read of the file.
type LocalStats struct {
	VerifiedTiles int
	VerifiedBytes uint64
	VerifyBytes   uint64
	RangeReads    uint64
	RangeBytes    uint64
}

// LocalRouter is a catalog-backed Source over a completed downloads
// directory. It uses the same sparse windows and mixed-band sampler as the
// HTTPS router, with the original download manifest as an additional lock.
// Keep the downloaded files read-only for the entire ingest. Close the
// router after all its window leases and reads are complete.
type LocalRouter struct {
	*Router
	files     *localFiles
	directory string
}

var _ source.Source = (*LocalRouter)(nil)

// NewLocalRouter opens the tiles directory and builds the routing index.
// Individual COGs remain unopened until needed. Use CheckFiles before a
// full job to check that all downloaded paths and sizes are present. On the
// first use of a tile, verify its SHA-256 by streaming its exact bytes. Later
// opens reuse the verified file identity, including after metadata eviction,
// and hash the tile again if nothing but its identity has changed.
func NewLocalRouter(ctx context.Context, c *Catalog, d *Downloads, tilesRoot string, opts *LocalOptions) (*LocalRouter, error) {
	if c == nil || c.Len() == 0 || d == nil || d.CatalogSHA256() != c.SHA256() || d.Len() != c.Len() || d.SourceBytes() != c.SourceBytes() {
		return nil, fmt.Errorf("glo30: downloads manifest must agree with the full validated catalog")
	}
	if tilesRoot == "" {
		return nil, fmt.Errorf("glo30: a local tiles directory is required")
	}
	var o LocalOptions
	if opts != nil {
		o = *opts
	}
	if o.MaxOpenFiles < 0 || o.MaxTilesPerWindow < 0 || o.MaxWindows < 0 || o.CacheTiles < 0 {
		return nil, fmt.Errorf("glo30: local resource limits must be positive or zero for defaults")
	}
	if o.MaxOpenFiles == 0 {
		o.MaxOpenFiles = 4
	}
	directory, err := filepath.Abs(tilesRoot)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	files := &localFiles{root: root, blocks: blockCache(o.BlockBytes), downloads: d, opts: o, slots: make(chan struct{}, o.MaxOpenFiles), verified: make(map[string]os.FileInfo)}
	files.verifyBuffers.New = func() any { b := make([]byte, 1<<20); return &b }
	r, err := newRouter(ctx, c, o.MaxTilesPerWindow, o.MaxWindows, o.CacheTiles, files.open)
	if err != nil {
		root.Close()
		return nil, err
	}
	r.checkTile = files.checkPath
	return &LocalRouter{Router: r, files: files, directory: directory}, nil
}

// Directory returns the absolute tiles directory for the local ingest lock.
func (r *LocalRouter) Directory() string { return r.directory }

// Close releases the confined directory handle after the job completes.
func (r *LocalRouter) Close() error { return r.files.root.Close() }

// Stats returns a concurrent-safe snapshot of this router's local I/O.
func (r *LocalRouter) Stats() LocalStats {
	r.files.mu.Lock()
	defer r.files.mu.Unlock()
	return r.files.stats
}

// CheckFiles performs a metadata-only preflight of every locked object. It
// accepts regular files of the exact catalog size inside the tiles root.
// SHA-256 verification is still required lazily on first data use.
func (r *LocalRouter) CheckFiles(ctx context.Context) error {
	for _, t := range r.catalog.tiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := r.files.stat(t); err != nil {
			return err
		}
	}
	return ctx.Err()
}

type localFiles struct {
	root          *os.Root
	blocks        *source.BlockCache
	downloads     *Downloads
	opts          LocalOptions
	slots         chan struct{}
	verifyBuffers sync.Pool  // of *[]byte, so that Put allocates nothing
	rehash        sync.Mutex // held while a renumbered tile is hashed again

	mu       sync.Mutex
	verified map[string]os.FileInfo
	stats    LocalStats
}

func (s *localFiles) open(ctx context.Context, t Tile) (*source.Raster, error) {
	if err := s.verify(ctx, t); err != nil {
		return nil, err
	}
	ds, err := cogsrc.Open(ctx, &localTileStore{files: s, tile: t}, t.Key, nil)
	if err != nil {
		return nil, err
	}
	frame := copernicusFrame()
	return source.NewRaster(ctx, ds, cogsrc.DataName, &source.RasterOptions{Frame: &frame, Cache: s.blocks, CacheKey: t.Key})
}

func checkSize(t Tile, info os.FileInfo) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("glo30: downloaded tile %q is not a regular file", t.Key)
	}
	if info.Size() != t.Size {
		return fmt.Errorf("glo30: downloaded tile %q has %d bytes, expected %d", t.Key, info.Size(), t.Size)
	}
	return nil
}

func (s *localFiles) stat(t Tile) (os.FileInfo, error) {
	info, err := s.root.Stat(t.Key)
	if err != nil {
		return nil, fmt.Errorf("glo30: downloaded tile %q: %w", t.Key, err)
	}
	if err := checkSize(t, info); err != nil {
		return nil, err
	}
	return info, nil
}

const identityChange = "file identity"

// Comparing the same opened file, its size and modification time catches
// ordinary changes and path replacements. Files must remain read-only:
// metadata checks cannot authenticate deliberate same-size, same-time edits.
func generationChanges(a, b os.FileInfo) string {
	var changes []string
	if !os.SameFile(a, b) {
		changes = append(changes, identityChange)
	}
	if a.Size() != b.Size() {
		changes = append(changes, fmt.Sprintf("size from %d to %d bytes", a.Size(), b.Size()))
	}
	if !a.ModTime().Equal(b.ModTime()) {
		changes = append(changes, fmt.Sprintf("modification time from %s to %s", a.ModTime().UTC(), b.ModTime().UTC()))
	}
	return strings.Join(changes, ", ")
}

// matchVerified compares a file with the verified one. A renumbered file
// differs in nothing but its identity. Any other change is an error.
//
// exFAT and FAT store no inode numbers. Linux makes one up when it loads a
// file's directory entry, and another one when it loads the entry again after
// dropping it from memory. Some FUSE and network file systems do the same. So
// a new number alone doesn't show that a tile was replaced: its bytes decide.
func (s *localFiles) matchVerified(t Tile, info os.FileInfo, operation string) (renumbered bool, err error) {
	s.mu.Lock()
	verified := s.verified[t.Key]
	s.mu.Unlock()
	if verified == nil {
		return false, fmt.Errorf("glo30: no verified identity for downloaded tile %q (%s)", t.Key, operation)
	}
	changes := generationChanges(verified, info)
	if changes != "" && changes != identityChange {
		return false, fmt.Errorf("glo30: verified downloaded tile %q changed during this ingest (%s, %s)", t.Key, operation, changes)
	}
	return changes != "", nil
}

// matchOpen checks an open tile against the verified one. It hashes a
// renumbered tile again and keeps the new identity if the bytes are still the
// manifest's. They count against the range budget, since the verification
// budget may cover each tile only once.
func (s *localFiles) matchOpen(ctx context.Context, t Tile, f *os.File, info os.FileInfo, operation string) error {
	if renumbered, err := s.matchVerified(t, info, operation); !renumbered {
		return err
	}
	// Another reader may have hashed the tile while this one waited.
	s.rehash.Lock()
	defer s.rehash.Unlock()
	if renumbered, err := s.matchVerified(t, info, operation); !renumbered {
		return err
	}
	if err := s.reserveRange(uint64(t.Size)); err != nil {
		return err
	}
	same, err := s.hash(ctx, t, f)
	if err != nil {
		return err
	}
	if !same {
		return fmt.Errorf("glo30: verified downloaded tile %q changed during this ingest (%s, %s, SHA-256)", t.Key, operation, identityChange)
	}
	after, err := f.Stat()
	if err != nil {
		return err
	}
	if changes := generationChanges(info, after); changes != "" {
		return fmt.Errorf("glo30: downloaded tile %q changed during verification (open file, %s)", t.Key, changes)
	}
	s.mu.Lock()
	s.verified[t.Key] = after
	s.mu.Unlock()
	return nil
}

// hash reads a whole open tile and reports whether it holds the manifest's
// bytes. It uses one reusable-size buffer per open descriptor.
func (s *localFiles) hash(ctx context.Context, t Tile, f *os.File) (bool, error) {
	h := sha256.New()
	buffer := s.verifyBuffers.Get().(*[]byte)
	defer s.verifyBuffers.Put(buffer)
	n, err := io.CopyBuffer(h, contextReader{ctx: ctx, r: io.NewSectionReader(f, 0, t.Size)}, *buffer)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	want := s.downloads.files[t.Key]
	return n == t.Size && bytes.Equal(h.Sum(nil), want[:]), nil
}

// reserveRange counts one read of n bytes before it happens.
func (s *localFiles) reserveRange(n uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !fitsBudget(s.stats.RangeReads, 1, s.opts.MaxRangeReads) || !fitsBudget(s.stats.RangeBytes, n, s.opts.MaxRangeBytes) {
		return fmt.Errorf("glo30: local range read budget exceeded")
	}
	s.stats.RangeReads++
	s.stats.RangeBytes += n
	return nil
}

// Check even cached rasters at the start and end of a lease: a small COG or
// metadata block can be served by the TIFF reader's cached prefix without
// making another Get. The local store separately checks actual range reads.
func (s *localFiles) checkPath(ctx context.Context, t Tile) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := s.stat(t)
	if err != nil {
		return err
	}
	const operation = "path check"
	if renumbered, err := s.matchVerified(t, info, operation); !renumbered {
		return err
	}
	return s.withFile(ctx, t, func(f *os.File, info os.FileInfo) error {
		return s.matchOpen(ctx, t, f, info, operation)
	})
}

func (s *localFiles) withFile(ctx context.Context, t Tile, visit func(*os.File, os.FileInfo) error) error {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := s.root.Open(t.Key)
	if err != nil {
		return fmt.Errorf("glo30: downloaded tile %q: %w", t.Key, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := checkSize(t, info); err != nil {
		return err
	}
	return visit(f, info)
}

func fitsBudget(used, amount, limit uint64) bool {
	return amount <= math.MaxUint64-used && (limit == 0 || used <= limit && amount <= limit-used)
}

// Router coalesces metadata opens for each tile, so a first verification is
// shared by concurrent callers. A failed or canceled check does not mark the
// file verified. Only another hash replaces an already-verified identity.
func (s *localFiles) verify(ctx context.Context, t Tile) error {
	s.mu.Lock()
	already := s.verified[t.Key] != nil
	s.mu.Unlock()
	if already {
		return s.checkPath(ctx, t)
	}
	return s.withFile(ctx, t, func(f *os.File, before os.FileInfo) error {
		s.mu.Lock()
		if !fitsBudget(s.stats.VerifyBytes, uint64(t.Size), s.opts.MaxVerifyBytes) {
			s.mu.Unlock()
			return fmt.Errorf("glo30: local verification byte budget exceeded")
		}
		s.stats.VerifyBytes += uint64(t.Size)
		s.mu.Unlock()
		same, err := s.hash(ctx, t, f)
		if err != nil {
			if ctx.Err() != nil {
				s.mu.Lock()
				s.stats.VerifyBytes -= uint64(t.Size)
				s.mu.Unlock()
			}
			return err
		}
		if !same {
			return fmt.Errorf("glo30: downloaded tile %q SHA-256 or size differs from manifest", t.Key)
		}
		after, err := f.Stat()
		if err != nil {
			return err
		}
		pathInfo, err := s.stat(t)
		if err != nil {
			return err
		}
		if changes := generationChanges(before, after); changes != "" {
			return fmt.Errorf("glo30: downloaded tile %q changed during verification (open file, %s)", t.Key, changes)
		}
		if changes := generationChanges(after, pathInfo); changes != "" {
			return fmt.Errorf("glo30: downloaded tile %q changed during verification (path check, %s)", t.Key, changes)
		}
		s.mu.Lock()
		s.verified[t.Key] = after
		s.stats.VerifiedTiles++
		s.stats.VerifiedBytes += uint64(t.Size)
		s.mu.Unlock()
		return nil
	})
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// localTileStore serves finite byte ranges for one already-verified TIFF. A
// new descriptor per range keeps cached rasters free of open file handles.
// It checks the same verified generation before and after every read.
type localTileStore struct {
	files *localFiles
	tile  Tile
}

var _ zarr.Store = (*localTileStore)(nil)

func (s *localTileStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	if key != s.tile.Key {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if r.Offset < 0 || r.Length <= 0 {
		return nil, false, fmt.Errorf("glo30: expected a finite local COG byte range")
	}
	if r.Offset > s.tile.Size || r.Length > s.tile.Size-r.Offset {
		return nil, true, &zarr.RangeError{Range: r, Size: s.tile.Size}
	}
	if r.Length > int64(math.MaxInt) {
		return nil, false, fmt.Errorf("glo30: local range exceeds addressable memory")
	}
	var data []byte
	err := s.files.withFile(ctx, s.tile, func(f *os.File, before os.FileInfo) error {
		if err := s.files.matchOpen(ctx, s.tile, f, before, "range open"); err != nil {
			return err
		}
		if err := s.files.reserveRange(uint64(r.Length)); err != nil {
			return err
		}
		data = make([]byte, int(r.Length))
		n, err := f.ReadAt(data, r.Offset)
		if err != nil && err != io.EOF {
			return err
		}
		if n != len(data) {
			return io.ErrUnexpectedEOF
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		after, err := f.Stat()
		if err != nil {
			return err
		}
		if changes := generationChanges(before, after); changes != "" {
			return fmt.Errorf("glo30: downloaded tile %q changed during range read (%s)", s.tile.Key, changes)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}
