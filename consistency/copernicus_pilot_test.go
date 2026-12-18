package consistency

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/solomonsealed/icechunk-go/storage"
	"github.com/solomonsealed/icechunk-utm/internal/copernicuspilot"
)

// TestCopernicusIngestPilot rehearses the fixed Kvalsund job offline. It
// exercises the same code as the bounded R2 pilot, and owns its local files.
func TestCopernicusIngestPilot(t *testing.T) {
	var dir string
	t.Run("local", func(t *testing.T) {
		crop, err := os.ReadFile(path.Join("testdata", copernicuspilot.Crop))
		if err != nil {
			t.Fatal(err)
		}
		ref, err := os.ReadFile(path.Join("testdata", copernicuspilot.Reference))
		if err != nil {
			t.Fatal(err)
		}
		dir = t.TempDir()
		st := &pilotStore{Local: storage.NewLocal(dir)}
		report, err := copernicuspilot.Ingest(t.Context(), st, nil, crop, st.counts)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("resumed ingest: %+v", report)
		read, err := copernicuspilot.Read(t.Context(), st, nil, ref)
		if err != nil {
			t.Fatal(err)
		}
		if read.Snapshot != report.Snapshot {
			t.Fatalf("read snapshot %s, want %s", read.Snapshot, report.Snapshot)
		}
		t.Logf("readback and GDAL replay: %+v", read)
		pilotInventory(t, dir)
	})
	if dir != "" {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pilot repository %s was not removed: %v", dir, err)
		}
	}
}

type pilotStore struct {
	*storage.Local
	gets, puts, readBytes, writtenBytes atomic.Int64
}

func (s *pilotStore) Get(ctx context.Context, key string, opts *storage.GetOptions) ([]byte, error) {
	data, err := s.Local.Get(ctx, key, opts)
	s.gets.Add(1)
	s.readBytes.Add(int64(len(data)))
	return data, err
}

func (s *pilotStore) GetVersion(ctx context.Context, key string) ([]byte, string, error) {
	data, version, err := s.Local.GetVersion(ctx, key)
	s.gets.Add(1)
	s.readBytes.Add(int64(len(data)))
	return data, version, err
}

func (s *pilotStore) Put(ctx context.Context, key string, data []byte, opts *storage.PutOptions) (string, error) {
	version, err := s.Local.Put(ctx, key, data, opts)
	s.puts.Add(1)
	s.writtenBytes.Add(int64(len(data)))
	return version, err
}

func (s *pilotStore) counts() copernicuspilot.Counts {
	return copernicuspilot.Counts{Gets: s.gets.Load(), Puts: s.puts.Load(), ReadBytes: s.readBytes.Load(), WrittenBytes: s.writtenBytes.Load()}
}

func pilotInventory(t *testing.T, dir string) {
	t.Helper()
	var files, manifests int
	var bytes, manifestBytes int64
	if err := fs.WalkDir(os.DirFS(dir), ".", func(key string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files++
		bytes += info.Size()
		if strings.HasPrefix(key, "manifests/") {
			manifests++
			manifestBytes += info.Size()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("after readback: %d files, %d bytes, %d manifests (%d bytes)", files, bytes, manifests, manifestBytes)
}
