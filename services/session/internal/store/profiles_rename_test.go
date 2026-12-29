package store

// Renames from the game, raced. One player pressing rename several times at once,
// and several players taking the same name at the same moment.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"uuid"
)

// TestConcurrentRenamesByOnePlayerGiveOneRename: ten renames by one player at once, to ten
// different names, under a 24 hour cooldown. The row lock makes them queue, so exactly one
// is saved and the other nine meet the cooldown it started. The row ends with the winner's
// name and Renamed is set on the winner only.
func TestConcurrentRenamesByOnePlayerGiveOneRename(t *testing.T) {
	db := testDB(t)
	id := renameTestPlayer(t, db)
	if _, _, err := db.InitProfile(t.Context(), id, fixedName("Player0910")); err != nil {
		t.Fatal(err)
	}

	const n = 10
	suffix := time.Now().UnixNano() % 1e6
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners []Profile
		tooSoon int
		other   []error
	)
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			p, err := db.RenameProfile(t.Context(), id, fmt.Sprintf("Race%d_%d", suffix, i), 24*time.Hour)
			mu.Lock()
			defer mu.Unlock()
			var soon *RenameTooSoonError
			switch {
			case err == nil:
				winners = append(winners, p)
			case errors.As(err, &soon):
				tooSoon++
			default:
				other = append(other, err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(other) > 0 {
		t.Fatalf("unexpected errors: %v", other)
	}
	if len(winners) != 1 || tooSoon != n-1 {
		t.Fatalf("%d renames saved and %d refused for the cooldown, want 1 and %d", len(winners), tooSoon, n-1)
	}
	if !winners[0].Renamed {
		t.Error("the saved rename does not say it changed the row")
	}
	got, err := db.GetProfile(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.DisplayName != winners[0].DisplayName || got.Discriminator != winners[0].Discriminator {
		t.Errorf("row is %s#%d, the saved rename answered %s#%d",
			got.DisplayName, got.Discriminator, winners[0].DisplayName, winners[0].Discriminator)
	}
	if got.NameChangedAt == nil {
		t.Error("name_changed_at was not set, so the cooldown would not hold")
	}
}

// TestPlayersTakingOneNameAtOnceGetDifferentNumbers: eight players who all hold number 7
// rename to the same name at the same moment, with names.unique off. Every rename is saved,
// and the (name, number) pairs are all different: the first keeps 7, and each later one hits
// the unique index and is retried with a free number.
func TestPlayersTakingOneNameAtOnceGetDifferentNumbers(t *testing.T) {
	db := testDB(t)
	const n = 8
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = renameTestPlayer(t, db)
		if _, err := db.Pool.Exec(t.Context(),
			`INSERT INTO player_profile (player_id, display_name, discriminator) VALUES ($1, $2, 7)`,
			ids[i].String(), fmt.Sprintf("Seat%d_%d_%d", time.Now().UnixNano()%1e6, i, profileSeq.Add(1))); err != nil {
			t.Fatal(err)
		}
	}
	name := fmt.Sprintf("Same%d_%d", time.Now().UnixNano()%1e6, profileSeq.Add(1))

	var wg sync.WaitGroup
	results := make([]Profile, n)
	errs := make([]error, n)
	start := make(chan struct{})
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = db.RenameProfile(t.Context(), ids[i], name, 0)
		}()
	}
	close(start)
	wg.Wait()

	seen := map[int]bool{}
	for i := range ids {
		if errs[i] != nil {
			t.Fatalf("player %d: %v", i, errs[i])
		}
		if results[i].DisplayName != name {
			t.Errorf("player %d is %q, want %q", i, results[i].DisplayName, name)
		}
		if seen[results[i].Discriminator] {
			t.Errorf("number %d was given twice for %q", results[i].Discriminator, name)
		}
		seen[results[i].Discriminator] = true
	}
	if !seen[7] {
		t.Error("nobody kept number 7, though the first rename to a free pair keeps the number")
	}
}

// TestRenameToTheSameNameSaysNothingChanged: a rename to the name the player already has is
// answered with the profile, and Renamed is false, so no event is sent for it.
func TestRenameToTheSameNameSaysNothingChanged(t *testing.T) {
	db := testDB(t)
	id := renameTestPlayer(t, db)
	if _, _, err := db.InitProfile(t.Context(), id, fixedName("Player0911")); err != nil {
		t.Fatal(err)
	}
	p, err := db.RenameProfile(t.Context(), id, "Player0911", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if p.Renamed {
		t.Error("a rename to the current name says it changed the row")
	}
}

// renameTestPlayer is freshPlayer with a cleanup that still runs its delete: t.Context() is
// already cancelled when cleanups run, so these tests use their own context and leave no
// rows behind in a reused test database.
func renameTestPlayer(t *testing.T, db *DB) uuid.UUID {
	t.Helper()
	id := uuid.NewV7()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = db.Pool.Exec(ctx, "delete from player_profile where player_id = $1", id.String())
	})
	return id
}
