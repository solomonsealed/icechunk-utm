package utmdb

import (
	"bytes"
	"errors"
	"maps"
	"testing"

	icechunk "github.com/solomonsealed/icechunk-go"
	"github.com/solomonsealed/icechunk-go/storage"
)

func scratchSetup(t *testing.T) (*storage.Memory, *DB, icechunk.SnapshotID, icechunk.SnapshotID) {
	t.Helper()
	st, db := stagedGrid(t)
	main := addAt(t, db, "main-before", 1)
	from, err := db.ForkScratch(ctx, "scratch")
	if err != nil {
		t.Fatal(err)
	}
	if from != main || scratchBranchTip(t, db, "scratch") != from || db.Branch != "main" {
		t.Fatalf("fork from %s, want %s, main DB branch %q", from, main, db.Branch)
	}
	scratch, err := Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	scratch.Branch = "scratch"
	tip := addAt(t, scratch, "scratch-work", 3)
	return st, db, from, tip
}

func scratchBranchTip(t *testing.T, db *DB, branch string) icechunk.SnapshotID {
	t.Helper()
	id, err := db.Repository().LookupBranch(ctx, branch)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func wantScratchConflict(t *testing.T, err error, from, winner icechunk.SnapshotID) {
	t.Helper()
	var conflict *icechunk.ConflictError
	if !errors.Is(err, icechunk.ErrConflict) || !errors.As(err, &conflict) {
		t.Fatalf("landing: %v, want *icechunk.ConflictError", err)
	}
	if conflict.Branch != "main" || conflict.Expected != from || conflict.Actual != winner {
		t.Fatalf("conflict %+v, want main %s -> %s", conflict, from, winner)
	}
}

func TestLandScratch(t *testing.T) {
	t.Run("reviewed snapshot", func(t *testing.T) {
		st, db, from, tip := scratchSetup(t)
		if got := cell(t, st, icechunk.AtBranch("main")); got != 1 {
			t.Fatalf("main before landing: %v", got)
		}
		// If more work reaches scratch after the caller reviews its snapshot,
		// LandScratch still lands that exact reviewed snapshot.
		scratch, err := Open(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		scratch.Branch = "scratch"
		later := addAt(t, scratch, "later-scratch-work", 4)
		if err := db.LandScratch(ctx, tip, from); err != nil {
			t.Fatal(err)
		}
		if scratchBranchTip(t, db, "main") != tip || scratchBranchTip(t, db, "scratch") != later {
			t.Fatal("landing did not preserve the reviewed snapshot and scratch branch")
		}
		if got := cell(t, st, icechunk.AtBranch("main")); got != 3 {
			t.Fatalf("main after landing: %v", got)
		}
		if got := cell(t, st, icechunk.AtBranch("scratch")); got != 4 {
			t.Fatalf("scratch after landing: %v", got)
		}
	})

	t.Run("main already moved", func(t *testing.T) {
		st, db, from, tip := scratchSetup(t)
		winner := addAt(t, db, "main-winner", 9)
		before := objects(t, st)
		wantScratchConflict(t, db.LandScratch(ctx, tip, from), from, winner)
		if !maps.EqualFunc(objects(t, st), before, bytes.Equal) {
			t.Fatal("refused landing changed repository objects")
		}
		if scratchBranchTip(t, db, "main") != winner || scratchBranchTip(t, db, "scratch") != tip ||
			cell(t, st, icechunk.AtBranch("main")) != 9 {
			t.Fatal("refused landing lost the winning main snapshot or scratch work")
		}
	})

	t.Run("another lineage", func(t *testing.T) {
		st, db, from, _ := scratchSetup(t)
		ancestors := history(t, st, icechunk.AtSnapshot(from))
		if len(ancestors) < 2 {
			t.Fatal("missing parent of saved main snapshot")
		}
		parent := ancestors[1]
		if err := db.repo.CreateBranch(ctx, "other", parent); err != nil {
			t.Fatal(err)
		}
		other, err := Open(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		other.Branch = "other"
		unrelated := addAt(t, other, "other-work", 5)
		before := objects(t, st)
		if err := db.LandScratch(ctx, unrelated, from); !errors.Is(err, ErrDiverged) {
			t.Fatalf("landing another lineage: %v, want ErrDiverged", err)
		}
		if scratchBranchTip(t, db, "main") != from || !maps.EqualFunc(objects(t, st), before, bytes.Equal) {
			t.Fatal("lineage refusal mutated repository")
		}
	})

	t.Run("main commits during reset", func(t *testing.T) {
		mem, db, from, tip := scratchSetup(t)
		st := &hooked{Memory: mem}
		lander, err := Open(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		var winner icechunk.SnapshotID
		var winningRepo []byte
		st.before = func(key string) error {
			if key == repoKey && winner == (icechunk.SnapshotID{}) {
				winner = addAt(t, db, "racing-main-winner", 9)
				winningRepo, err = mem.Get(ctx, repoKey, nil)
				return err
			}
			return nil
		}
		err = lander.LandScratch(ctx, tip, from)
		if winner == (icechunk.SnapshotID{}) {
			t.Fatal("rival did not commit before the conditional write")
		}
		wantScratchConflict(t, err, from, winner)
		after, err := mem.Get(ctx, repoKey, nil)
		if err != nil || !bytes.Equal(after, winningRepo) {
			t.Fatalf("racing landing changed the winning repo object: %v", err)
		}
		if scratchBranchTip(t, db, "main") != winner || scratchBranchTip(t, db, "scratch") != tip ||
			cell(t, mem, icechunk.AtBranch("main")) != 9 {
			t.Fatal("racing landing lost the winning main snapshot or scratch work")
		}
	})

	t.Run("missing saved main", func(t *testing.T) {
		st, db, _, tip := scratchSetup(t)
		before := objects(t, st)
		if err := db.LandScratch(ctx, tip, icechunk.SnapshotID{}); err == nil {
			t.Fatal("landing without the saved main snapshot succeeded")
		}
		if !maps.EqualFunc(objects(t, st), before, bytes.Equal) {
			t.Fatal("landing without the saved main snapshot mutated repository")
		}
	})
}
