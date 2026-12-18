package main

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/solomonsealed/icechunk-go/storage"
)

const planFile = ".glo30-plan.json"
const fsLock = ".icechunk-go.lock"
const fullLock = ".glo30-full.lock"

// localReader deliberately exposes only reading and listing, even though the
// underlying local storage also implements Writer.
type localReader struct{ local *storage.Local }

func (r localReader) Get(ctx context.Context, key string, opts *storage.GetOptions) ([]byte, error) {
	return r.local.Get(ctx, key, opts)
}
func (r localReader) List(ctx context.Context, prefix string) ([]string, error) {
	return r.local.List(ctx, prefix)
}

type objectStats struct {
	Objects uint64 `json:"objects"`
	Bytes   uint64 `json:"logical_bytes"`
}

type prefixStats struct {
	Prefix string `json:"prefix"`
	objectStats
}

type retainedReport struct {
	Files         objectStats   `json:"retained_files"`
	Bookkeeping   objectStats   `json:"local_plan_file"`
	Objects       objectStats   `json:"repository_objects"`
	ExcludedLocks []string      `json:"excluded_filesystem_locks"`
	Prefixes      []prefixStats `json:"prefixes"`
}

type inventory struct {
	files  map[string]uint64
	report retainedReport
}

func addBytes(dst *uint64, n uint64) error {
	if n > math.MaxUint64-*dst {
		return fmt.Errorf("byte count overflow")
	}
	*dst += n
	return nil
}

func (s *objectStats) add(size uint64) error {
	if err := addBytes(&s.Bytes, size); err != nil {
		return err
	}
	s.Objects++
	return nil
}

// Local file sizes are stat-only. Do not open any chunk payload here.
func collectInventory(ctx context.Context, root string) (*inventory, error) {
	if root == "" || strings.Contains(root, "://") {
		return nil, fmt.Errorf("expected an explicit local directory")
	}
	st, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("repository must be a real directory")
	}
	if _, err := os.Lstat(filepath.Join(root, ".glo30-active")); !os.IsNotExist(err) {
		return nil, fmt.Errorf("repository has an active or interrupted ingest marker")
	}
	v := &inventory{files: map[string]uint64{}}
	prefixes := map[string]objectStats{}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() < 0 {
			return fmt.Errorf("nonregular repository entry %q", path)
		}
		key, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		key = filepath.ToSlash(key)
		if key == fsLock || key == fullLock {
			v.report.ExcludedLocks = append(v.report.ExcludedLocks, key)
			return nil
		}
		size := uint64(info.Size())
		v.files[key] = size
		if err := v.report.Files.add(size); err != nil {
			return err
		}
		if key == planFile {
			return v.report.Bookkeeping.add(size)
		}
		if err := v.report.Objects.add(size); err != nil {
			return err
		}
		prefix, _, _ := strings.Cut(key, "/")
		stats := prefixes[prefix]
		if err := stats.add(size); err != nil {
			return err
		}
		prefixes[prefix] = stats
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, prefix := range slices.Sorted(maps.Keys(prefixes)) {
		v.report.Prefixes = append(v.report.Prefixes, prefixStats{Prefix: prefix, objectStats: prefixes[prefix]})
	}
	return v, nil
}

func (v *inventory) require(key string) (uint64, error) {
	size, ok := v.files[key]
	if !ok || size == 0 {
		return 0, fmt.Errorf("missing or empty repository object %q", key)
	}
	return size, nil
}
