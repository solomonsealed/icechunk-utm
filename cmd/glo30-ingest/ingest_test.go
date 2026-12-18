package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
	utmdb "github.com/solomonsealed/icechunk-utm"
	"github.com/solomonsealed/icechunk-utm/source"
	"github.com/solomonsealed/icechunk-utm/space"
)

var fixtures = filepath.Join("..", "..", "consistency", "testdata", "copernicus-mosaic")

func copyAsset(t *testing.T, src, dst string) []byte {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0600); err != nil {
		t.Fatal(err)
	}
	return b
}

func fileDigests(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err == nil {
			out[p] = digest(b)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

type interruptedSource struct {
	*source.COGMosaic
	cancel context.CancelFunc
}

func (s *interruptedSource) Fill(ctx context.Context, w space.Window, dst []float64, valid []bool) error {
	if w.Zone == 35 {
		s.cancel()
		return context.Canceled
	}
	return s.COGMosaic.Fill(ctx, w, dst, valid)
}

func TestLocalIngestResume(t *testing.T) {
	ctx := t.Context()
	assets := t.TempDir()
	manifestPath := filepath.Join(assets, "lock.json")
	manifestData := copyAsset(t, filepath.Join(fixtures, "lock.json"), manifestPath)
	var m localManifest
	if err := decodeJSON(manifestData, &m); err != nil {
		t.Fatal(err)
	}
	for _, a := range m.Tiles {
		copyAsset(t, filepath.Join(fixtures, a.Key), filepath.Join(assets, a.Key))
	}
	planArgs := []string{"plan", "-assets", assets, "-manifest", manifestPath, "-manifest-sha256", digest(manifestData),
		"-max-input-bytes", "9011", "-max-chunks", "100", "-max-repo-bytes", "16777216", "-max-repo-objects", "256", "-timeout", "5m"}
	var out, again bytes.Buffer
	if err := run(ctx, planArgs, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, planArgs, &again, io.Discard); err != nil || !bytes.Equal(out.Bytes(), again.Bytes()) {
		t.Fatalf("plan is not deterministic: %v", err)
	}
	lock := out.Bytes()
	var p ingestPlan
	if err := decodeJSON(lock, &p); err != nil || !slices.Equal(p.Zones, []space.Zone{34, 35}) || p.InputBytes != 9011 || len(p.Overviews) != 4 {
		t.Fatalf("wrong plan: %+v, %v", p, err)
	}
	planPath := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planPath, lock, 0600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "world")
	args := []string{"run", "-assets", assets, "-plan", planPath, "-plan-sha256", digest(lock), "-repo", root}
	wrong := slices.Clone(args)
	wrong[6] = strings.Repeat("0", 64)
	if err := run(ctx, wrong, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted a wrong plan digest")
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrong digest created output: %v", err)
	}
	// Candidate, input and repository limits are required, and preflight
	// fails before the output path exists.
	tooSmall := slices.Clone(planArgs)
	tooSmall[8] = "9010"
	if err := run(ctx, tooSmall, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted insufficient input cap")
	}
	tooSmall = slices.Clone(planArgs)
	tooSmall[10] = "1"
	if err := run(ctx, tooSmall, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted insufficient candidate cap")
	}
	// Refuse even an empty pre-existing output directory that lacks a marker.
	foreign := t.TempDir()
	if err := os.WriteFile(filepath.Join(foreign, "keep"), []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	foreignBefore := fileDigests(t, foreign)
	foreignArgs := slices.Clone(args)
	foreignArgs[len(foreignArgs)-1] = foreign
	if err := run(ctx, foreignArgs, io.Discard, io.Discard); err == nil || !reflect.DeepEqual(foreignBefore, fileDigests(t, foreign)) {
		t.Fatalf("foreign repository was accepted or altered: %v", err)
	}
	// Interrupt the real sampling at the second zone. The first completed
	// native commit is durable, the second stays uncommitted, and no tag exists.
	src, err := openSource(ctx, assets, m, p.Limits)
	if err != nil {
		t.Fatal(err)
	}
	cut, cancel := context.WithCancel(ctx)
	defer cancel()
	partial, err := executeLocal(cut, root, &p, lock, &interruptedSource{src, cancel})
	if !errors.Is(err, context.Canceled) || partial == nil || partial.Ingest == nil || len(partial.Ingest.Snapshots) != 1 || partial.Ingest.Chunks["34"] == 0 {
		t.Fatalf("interrupted result %+v, err %v", partial, err)
	}
	first := partial.Ingest.Snapshots["34"]
	db, err := utmdb.Open(ctx, storage.NewLocal(root), nil)
	if err != nil {
		t.Fatal(err)
	}
	if tags, err := db.Repository().ListTags(ctx); err != nil || len(tags) != 0 {
		t.Fatalf("interrupted tags %v (%v)", tags, err)
	}
	if tip, err := db.Repository().LookupBranch(ctx, "main"); err != nil || tip.String() != first {
		t.Fatalf("interrupted tip %v (%v)", tip, err)
	}
	before := fileDigests(t, root)
	changed := filepath.Join(assets, m.Tiles[0].Key)
	original, err := os.ReadFile(changed)
	if err != nil {
		t.Fatal(err)
	}
	mutated := slices.Clone(original)
	mutated[len(mutated)-1] ^= 1
	if err := os.WriteFile(changed, mutated, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, args, io.Discard, io.Discard); err == nil || !reflect.DeepEqual(before, fileDigests(t, root)) {
		t.Fatalf("changed input was accepted or altered the repository: %v", err)
	}
	if err := os.Remove(changed); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, args, io.Discard, io.Discard); err == nil || !reflect.DeepEqual(before, fileDigests(t, root)) {
		t.Fatalf("missing input was accepted or altered the repository: %v", err)
	}
	if err := os.WriteFile(changed, original, 0600); err != nil {
		t.Fatal(err)
	}
	modified := p
	modified.Limits.Chunks++
	other, _ := json.Marshal(modified)
	if _, err := executeLocal(ctx, root, &modified, other, src); err == nil || !reflect.DeepEqual(before, fileDigests(t, root)) {
		t.Fatalf("different plan was accepted or altered the repository: %v", err)
	}
	out.Reset()
	if err := run(ctx, args, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var result runResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Ingest == nil || !slices.Equal(result.Ingest.Skipped, []space.Zone{34}) ||
		len(result.Ingest.Snapshots) != 1 || result.Ingest.Chunks["35"] == 0 || result.Overview == nil || result.FinalSnapshot == result.NativeSnapshot {
		t.Fatalf("resume failed: %+v, %v", result, err)
	}
	if result.Ingest.Snapshots["35"] != result.NativeSnapshot {
		t.Fatal("native tag is not second zone commit")
	}
	db, err = utmdb.Open(ctx, storage.NewLocal(root), nil)
	if err != nil {
		t.Fatal(err)
	}
	var history []string
	for si, err := range db.Repository().Ancestry(ctx, icechunk.AtTag(result.FinalTag)) {
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, si.ID.String())
		if len(history) == 3 {
			break
		}
	}
	if !slices.Equal(history, []string{result.FinalSnapshot, result.NativeSnapshot, first}) {
		t.Fatalf("want one native commit per zone plus overview commit: %v", history)
	}
	checkTaggedDEM(t, db, result.FinalTag)
	finished := fileDigests(t, root)
	out.Reset()
	if err := run(ctx, args, &out, io.Discard); err != nil || !reflect.DeepEqual(finished, fileDigests(t, root)) {
		t.Fatalf("idempotent rerun altered repository: %v", err)
	}
	var repeat runResult
	if err := json.Unmarshal(out.Bytes(), &repeat); err != nil || repeat.FinalSnapshot != result.FinalSnapshot || repeat.Ingest != nil || repeat.Overview != nil {
		t.Fatalf("idempotent result %+v, %v", repeat, err)
	}
	// An external write to the owned repository invalidates the locked
	// history. Even an unrelated group is a reason to refuse further writes.
	s, err := db.Repository().WritableSession(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateGroup(ctx, "/unrelated", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit(ctx, "foreign update", nil); err != nil {
		t.Fatal(err)
	}
	foreignBefore = fileDigests(t, root)
	if err := run(ctx, args, io.Discard, io.Discard); err == nil || !reflect.DeepEqual(foreignBefore, fileDigests(t, root)) {
		t.Fatalf("foreign commit accepted or altered repository: %v", err)
	}
}

func checkTaggedDEM(t *testing.T, db *utmdb.DB, tag string) {
	t.Helper()
	var ref struct {
		Targets []struct {
			Zone         space.Zone `json:"zone"`
			X0, Y1       float64
			Size         uint64
			File, SHA256 string
			Valid        int
		}
	}
	b, err := os.ReadFile(filepath.Join(fixtures, "reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &ref); err != nil {
		t.Fatal(err)
	}
	r, err := db.Reader(t.Context(), icechunk.AtTag(tag))
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range ref.Targets {
		lay := space.Layout{Zone: target.Zone, Level: space.M25}
		row, col, ok := lay.CellOf(target.X0+12.5, target.Y1-12.5)
		if !ok {
			t.Fatal("reference window is outside the grid")
		}
		win := space.Window{Zone: target.Zone, Level: space.M25, Row: row, Col: col, Rows: target.Size, Cols: target.Size}
		v, err := r.ReadWindow(t.Context(), layerName, win, nil)
		if err != nil {
			t.Fatal(err)
		}
		values := v.Float64s()
		raw, err := os.ReadFile(filepath.Join(fixtures, target.File))
		if err != nil || digest(raw) != target.SHA256 || len(raw) != len(values)*4 {
			t.Fatalf("bad reference %s: %v", target.File, err)
		}
		valid := 0
		var x, y float64
		for i, got := range values {
			want := float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:])))
			if math.IsNaN(want) != math.IsNaN(got) || !math.IsNaN(want) && math.Abs(got-want) > 0.01 {
				t.Fatalf("zone %s cell %d: got %v, GDAL %v", target.Zone, i, got, want)
			}
			if !math.IsNaN(want) {
				valid++
				x, y = lay.CellCentre(row+uint64(i)/target.Size, col+uint64(i)%target.Size)
			}
		}
		if valid != target.Valid || valid == 0 {
			t.Fatalf("zone %s: valid %d, want %d", target.Zone, valid, target.Valid)
		}
		for _, level := range space.M25.Overviews() {
			row, col, ok := (space.Layout{Zone: target.Zone, Level: level}).CellOf(x, y)
			if !ok {
				t.Fatal("overview coordinate is outside the zone")
			}
			v, err := r.ReadWindow(t.Context(), layerName, space.Window{Zone: target.Zone, Level: level, Row: row, Col: col, Rows: 1, Cols: 1}, nil)
			if err != nil || math.IsNaN(v.Float64s()[0]) {
				t.Fatalf("zone %s overview %s not populated: %v", target.Zone, level, err)
			}
		}
	}
}

func TestLocalBudgetAndClaim(t *testing.T) {
	root := filepath.Join(t.TempDir(), "world")
	caps := limits{OutputBytes: 10, Objects: 4}
	lock := []byte("1234")
	st, release, err := claimLocal(root, lock, caps)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, _, err := claimLocal(root, lock, caps); err == nil {
		t.Fatal("concurrent executor accepted")
	}
	if _, err := st.Put(t.Context(), "a", []byte("12345"), nil); err != nil {
		t.Fatal(err)
	}
	before := fileDigests(t, root)
	if _, err := st.Put(t.Context(), "a", []byte("12"), nil); err == nil || !reflect.DeepEqual(before, fileDigests(t, root)) {
		t.Fatalf("replacement passed byte reserve: %v", err)
	}
	if _, err := st.Put(t.Context(), "b", []byte("1"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(t.Context(), "c", nil, nil); err == nil {
		t.Fatal("object cap exceeded")
	}
	if err := st.Delete(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(t.Context(), "c", []byte("12345"), nil); err != nil {
		t.Fatal(err)
	}
	if st.bytes != 10 {
		t.Fatalf("unexpected accounted bytes %d", st.bytes)
	}
	if got, err := st.Get(t.Context(), "c", nil); err != nil || string(got) != "12345" {
		t.Fatal(fmt.Errorf("wrong capped file: %s %v", got, err))
	}
}

// Resume at the other transaction boundary, where the native tag already
// exists. If the overview commit also exists but its tag is still missing,
// the runner only creates the missing tag, never another overview commit.
func TestResumeAfterNativeCommit(t *testing.T) {
	ctx := t.Context()
	data, err := os.ReadFile(filepath.Join(fixtures, "lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m localManifest
	if err := decodeJSON(data, &m); err != nil {
		t.Fatal(err)
	}
	caps := limits{InputBytes: 9011, Chunks: 100, OutputBytes: 16 << 20, Objects: 256, Timeout: 5 * time.Minute}
	src, err := openSource(ctx, fixtures, m, caps)
	if err != nil {
		t.Fatal(err)
	}
	p, err := buildPlan(ctx, src, m, digest(data), caps)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	hash := digest(lock)
	for _, rebuild := range []bool{false, true} {
		t.Run(fmt.Sprintf("overview_commit_%t", rebuild), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "world")
			st, release, err := claimLocal(path, lock, caps)
			if err != nil {
				t.Fatal(err)
			}
			db, err := utmdb.Create(ctx, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.CreateLayer(ctx, lockedLayer(p, hash)); err != nil {
				t.Fatal(err)
			}
			native, err := db.Ingest(ctx, utmdb.Patch{Layer: layerName, Source: src}, &utmdb.IngestOptions{Source: sourceName, Lock: lock, Zones: p.Zones, Tag: ingestTag(hash)})
			if err != nil {
				t.Fatal(err)
			}
			var already icechunk.SnapshotID
			if rebuild {
				res, err := db.RebuildOverviews(ctx, layerName, nil)
				if err != nil {
					t.Fatal(err)
				}
				already = res.Snapshot
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
			res, err := executeLocal(ctx, path, p, lock, src)
			if err != nil || res.NativeSnapshot != native.Tagged.String() || !slices.Equal(res.Ingest.Skipped, p.Zones) || len(res.Ingest.Snapshots) != 0 {
				t.Fatalf("resume from native tag: %+v %v", res, err)
			}
			if rebuild && (res.Overview != nil || res.FinalSnapshot != already.String()) || !rebuild && res.Overview == nil {
				t.Fatalf("unexpected overview recovery: %+v", res)
			}
		})
	}
}
