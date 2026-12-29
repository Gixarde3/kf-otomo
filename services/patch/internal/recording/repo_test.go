package recording_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/testdb"
)

// These tests need a real Postgres, because "the same id with a different digest is refused
// and the stored row still describes the first upload" is a property of the SQL, not of this
// package. They skip when PATCH_TEST_RECORDINGS_DATABASE_URL is unset.

func fixture(id string, content []byte, players ...string) recording.Recording {
	return recording.Recording{
		ID:      id,
		Kind:    "replay",
		Size:    int64(len(content)),
		SHA256:  digest(content),
		Meta:    json.RawMessage(`{"map":"arena"}`),
		Players: players,
	}
}

func newRepo(t *testing.T) *recording.Repo {
	t.Helper()
	return recording.NewRepo(testdb.Open(t))
}

// TestRepoPutIsIdempotent: the same bytes and metadata are accepted once, and a second upload
// adds no row.
func TestRepoPutIsIdempotent(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := fixture("match-1", []byte("replay one"), "player-a", "player-b")

	first, created, err := repo.Put(ctx, rec)
	if err != nil {
		t.Fatalf("first Put: %v", err)
	}
	if !created {
		t.Error("first Put did not report a create")
	}
	if len(first.Players) != 2 || first.CreatedAt.IsZero() {
		t.Errorf("stored recording = %+v, want two players and a created_at", first)
	}

	second, created, err := repo.Put(ctx, rec)
	if err != nil {
		t.Fatalf("second Put: %v", err)
	}
	if created {
		t.Error("second Put reported a create; it must be a no-op")
	}
	if second.SHA256 != rec.SHA256 {
		t.Errorf("second Put returned sha %q, want %q", second.SHA256, rec.SHA256)
	}

	list, err := repo.ListForPlayer(ctx, "player-a", 10)
	if err != nil {
		t.Fatalf("ListForPlayer: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("list has %d recordings, want 1", len(list))
	}
}

// TestRepoPutUnionsPlayers: a retry that omits a player must not take that player's access
// away, because the retry could be a truncated request rather than a correction.
func TestRepoPutUnionsPlayers(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := fixture("match-2", []byte("replay two"), "player-a")

	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatalf("first Put: %v", err)
	}
	again := rec
	again.Players = []string{"player-b"}
	stored, _, err := repo.Put(ctx, again)
	if err != nil {
		t.Fatalf("second Put: %v", err)
	}
	if len(stored.Players) != 2 {
		t.Errorf("players = %v, want both", stored.Players)
	}
	for _, p := range []string{"player-a", "player-b"} {
		if _, err := repo.GetForPlayer(ctx, rec.ID, p); err != nil {
			t.Errorf("GetForPlayer(%s): %v", p, err)
		}
	}
}

// TestRepoPutRefusesADifferentDigest is the acceptance criterion: a second upload of the same
// id with different bytes is refused, and the stored recording is still the first one.
func TestRepoPutRefusesADifferentDigest(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	original := fixture("match-3", []byte("the original replay"), "player-a")

	if _, _, err := repo.Put(ctx, original); err != nil {
		t.Fatalf("first Put: %v", err)
	}

	replacement := original
	replacement.SHA256 = digest([]byte("a different replay"))
	replacement.Size = int64(len("a different replay"))
	if _, _, err := repo.Put(ctx, replacement); !errors.Is(err, recording.ErrConflict) {
		t.Fatalf("Put over an existing id = %v, want ErrConflict", err)
	}

	stored, err := repo.GetForPlayer(ctx, original.ID, "player-a")
	if err != nil {
		t.Fatalf("GetForPlayer: %v", err)
	}
	if stored.SHA256 != original.SHA256 {
		t.Errorf("stored sha = %q, want the original %q", stored.SHA256, original.SHA256)
	}
}

// TestRepoPutTreatsMetaSemantically: meta is compared as jsonb, so a retry that spells the
// same object with a different key order is the same metadata, not a conflict.
func TestRepoPutTreatsMetaSemantically(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := fixture("match-4", []byte("replay four"), "player-a")
	rec.Meta = json.RawMessage(`{"a":1,"b":2}`)

	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatalf("first Put: %v", err)
	}
	rec.Meta = json.RawMessage(`{"b": 2, "a": 1}`)
	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatalf("Put with the same object in another key order = %v, want it accepted", err)
	}
}

// TestRepoConflictingKindIsARefusal: the digest is not the whole identity of a recording. The
// same bytes stored as a different kind is a different recording, so the id is taken.
func TestRepoConflictingKindIsARefusal(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := fixture("match-5", []byte("replay five"), "player-a")

	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatalf("first Put: %v", err)
	}
	other := rec
	other.Kind = "demo"
	if _, _, err := repo.Put(ctx, other); !errors.Is(err, recording.ErrConflict) {
		t.Fatalf("Put with a different kind = %v, want ErrConflict", err)
	}
}

// TestRepoGetForPlayerHidesOtherRecordings: a player who was not in a recording must not be
// able to tell it from one that does not exist.
func TestRepoGetForPlayerHidesOtherRecordings(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	if _, _, err := repo.Put(ctx, fixture("match-6", []byte("replay six"), "player-a")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	for _, id := range []string{"match-6", "does-not-exist"} {
		if _, err := repo.GetForPlayer(ctx, id, "player-b"); !errors.Is(err, recording.ErrNotFound) {
			t.Errorf("GetForPlayer(%q, player-b) = %v, want ErrNotFound", id, err)
		}
	}
}

// TestRepoListIsScopedToThePlayer: the list is the caller's recordings and only those, newest
// first, with meta and players intact.
func TestRepoListIsScopedToThePlayer(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	if _, _, err := repo.Put(ctx, fixture("match-a", []byte("a"), "player-a", "player-b")); err != nil {
		t.Fatalf("Put match-a: %v", err)
	}
	// created_at defaults to now(), which two inserts in one transaction batch can share, so
	// the tie-break is exercised rather than relied on: the assertions below only require
	// membership, not order, when the timestamps collide.
	time.Sleep(2 * time.Millisecond)
	if _, _, err := repo.Put(ctx, fixture("match-b", []byte("b"), "player-b")); err != nil {
		t.Fatalf("Put match-b: %v", err)
	}

	got, err := repo.ListForPlayer(ctx, "player-a", 10)
	if err != nil {
		t.Fatalf("ListForPlayer(player-a): %v", err)
	}
	if len(got) != 1 || got[0].ID != "match-a" {
		t.Fatalf("player-a list = %+v, want only match-a", got)
	}
	if string(got[0].Meta) != `{"map": "arena"}` {
		t.Errorf("meta = %s, want the stored object", got[0].Meta)
	}
	if len(got[0].Players) != 2 {
		t.Errorf("players = %v, want both", got[0].Players)
	}

	got, err = repo.ListForPlayer(ctx, "player-b", 10)
	if err != nil {
		t.Fatalf("ListForPlayer(player-b): %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("player-b list has %d recordings, want 2", len(got))
	}
	if got[0].ID != "match-b" {
		t.Errorf("player-b list is not newest first: %s before %s", got[0].ID, got[1].ID)
	}

	got, err = repo.ListForPlayer(ctx, "player-c", 10)
	if err != nil {
		t.Fatalf("ListForPlayer(player-c): %v", err)
	}
	if len(got) != 0 {
		t.Errorf("player-c list = %+v, want empty", got)
	}
}

// TestRepoDeleteIsIdempotent: the delete route has to succeed on a retry, and it must report
// the digest it freed so the caller can decide about the bytes.
func TestRepoDeleteIsIdempotent(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := fixture("match-7", []byte("replay seven"), "player-a")
	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatalf("Put: %v", err)
	}

	sha, deleted, err := repo.Delete(ctx, rec.ID)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if !deleted || sha != rec.SHA256 {
		t.Fatalf("Delete = (%q, %v), want (%q, true)", sha, deleted, rec.SHA256)
	}

	sha, deleted, err = repo.Delete(ctx, rec.ID)
	if err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if deleted || sha != "" {
		t.Errorf("second Delete = (%q, %v), want (\"\", false)", sha, deleted)
	}

	if _, err := repo.GetForPlayer(ctx, rec.ID, "player-a"); !errors.Is(err, recording.ErrNotFound) {
		t.Errorf("GetForPlayer after delete = %v, want ErrNotFound", err)
	}
	if referenced, err := repo.SHAReferenced(ctx, rec.SHA256); err != nil || referenced {
		t.Errorf("SHAReferenced after delete = (%v, %v), want (false, nil)", referenced, err)
	}
}

// TestRepoSHARefencedCountsSharedBytes: two recordings can share a digest, and the second one
// is what keeps the bytes alive.
func TestRepoSHARefencedCountsSharedBytes(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	content := []byte("identical replay")
	first := fixture("match-8a", content, "player-a")
	second := fixture("match-8b", content, "player-b")

	for _, rec := range []recording.Recording{first, second} {
		if _, _, err := repo.Put(ctx, rec); err != nil {
			t.Fatalf("Put %s: %v", rec.ID, err)
		}
	}

	if _, _, err := repo.Delete(ctx, first.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	referenced, err := repo.SHAReferenced(ctx, first.SHA256)
	if err != nil {
		t.Fatalf("SHAReferenced: %v", err)
	}
	if !referenced {
		t.Error("the digest was reported unreferenced while a second recording still names it")
	}
}

// stamped returns a fixture carrying tags, for the tag and curated-list queries.
func stamped(id string, content string, tags ...string) recording.Recording {
	rec := fixture(id, []byte(content), "player-a")
	rec.Tags = tags
	return rec
}

// repoAndPool opens the throwaway database once and returns both the repository and the pool
// the test stamps rows through.
func repoAndPool(t *testing.T) (*recording.Repo, *pgxpool.Pool) {
	t.Helper()
	pool := testdb.Open(t)
	return recording.NewRepo(pool), pool
}

// setCreatedAt pins a stored row's created_at so an order assertion does not depend on how
// fast two inserts happened to run.
func setCreatedAt(t *testing.T, db *pgxpool.Pool, id string, at time.Time) {
	t.Helper()

	if _, err := db.Exec(context.Background(),
		`UPDATE recording SET created_at = $2 WHERE recording_id = $1`, id, at); err != nil {
		t.Fatalf("stamp %s: %v", id, err)
	}
}

// ids is the recording id of each row, in order.
func ids(list []recording.Recording) []string {
	out := make([]string, 0, len(list))
	for _, rec := range list {
		out = append(out, rec.ID)
	}
	return out
}

// TestRepoStoresTags: tags survive the round trip, a tag lookup answers with the row, and a
// retry that names one more tag unions instead of replacing the list.
func TestRepoStoresTags(t *testing.T) {
	repo, db := repoAndPool(t)
	ctx := context.Background()
	rec := stamped("match-tag-1", "a tagged replay", "season:3", "mode-b")

	stored, created, err := repo.Put(ctx, rec)
	if err != nil || !created {
		t.Fatalf("Put = (%v, %v), want a create", created, err)
	}
	if want := []string{"mode-b", "season:3"}; !reflect.DeepEqual(stored.Tags, want) {
		t.Errorf("stored tags = %v, want %v", stored.Tags, want)
	}

	for _, tag := range []string{"season:3", "mode-b"} {
		list, err := repo.ListByTag(ctx, tag, 10)
		if err != nil {
			t.Fatalf("ListByTag(%s): %v", tag, err)
		}
		if len(list) != 1 || list[0].ID != rec.ID {
			t.Errorf("ListByTag(%s) = %v, want just %s", tag, ids(list), rec.ID)
		}
		if !reflect.DeepEqual(list[0].Players, []string{"player-a"}) {
			t.Errorf("ListByTag(%s) players = %v, want the row's players", tag, list[0].Players)
		}
	}
	for _, tag := range []string{"unrelated", "season:4"} {
		list, err := repo.ListByTag(ctx, tag, 10)
		if err != nil {
			t.Fatalf("ListByTag(%s): %v", tag, err)
		}
		if len(list) != 0 {
			t.Errorf("ListByTag(%s) = %v, want nothing", tag, ids(list))
		}
	}

	// A retry that names a new tag adds it; the ones already stored stay.
	retry := rec
	retry.Tags = []string{"featured"}
	again, created, err := repo.Put(ctx, retry)
	if err != nil || created {
		t.Fatalf("second Put = (%v, %v), want an accepted retry", created, err)
	}
	if want := []string{"featured", "mode-b", "season:3"}; !reflect.DeepEqual(again.Tags, want) {
		t.Errorf("tags after a retry = %v, want %v", again.Tags, want)
	}

	// The database agrees, and the array column is never NULL.
	var dbTags []string
	if err := db.QueryRow(ctx, `SELECT tags FROM recording WHERE recording_id = $1`, rec.ID).Scan(&dbTags); err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if want := []string{"featured", "mode-b", "season:3"}; !reflect.DeepEqual(dbTags, want) {
		t.Errorf("stored array = %v, want %v", dbTags, want)
	}
}

// TestRepoListByTagIsNewestFirstAndLimited: a tag's page is the newest N, ties broken on id.
func TestRepoListByTagIsNewestFirstAndLimited(t *testing.T) {
	repo, db := repoAndPool(t)
	ctx := context.Background()
	base := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)

	for i, id := range []string{"match-tag-2a", "match-tag-2b", "match-tag-2c"} {
		if _, _, err := repo.Put(ctx, stamped(id, "replay "+id, "beta")); err != nil {
			t.Fatalf("Put %s: %v", id, err)
		}
		setCreatedAt(t, db, id, base.Add(time.Duration(i)*time.Minute))
	}
	if _, _, err := repo.Put(ctx, stamped("match-tag-2d", "another", "gamma")); err != nil {
		t.Fatalf("Put gamma: %v", err)
	}

	all, err := repo.ListByTag(ctx, "beta", 10)
	if err != nil {
		t.Fatalf("ListByTag: %v", err)
	}
	if want := []string{"match-tag-2c", "match-tag-2b", "match-tag-2a"}; !reflect.DeepEqual(ids(all), want) {
		t.Errorf("beta = %v, want %v", ids(all), want)
	}

	page, err := repo.ListByTag(ctx, "beta", 2)
	if err != nil {
		t.Fatalf("ListByTag limit: %v", err)
	}
	if want := []string{"match-tag-2c", "match-tag-2b"}; !reflect.DeepEqual(ids(page), want) {
		t.Errorf("beta limit 2 = %v, want %v", ids(page), want)
	}

	// Two rows in the same microsecond are ordered by recording_id.
	tie := base.Add(time.Hour)
	for _, id := range []string{"match-tag-2f", "match-tag-2e"} {
		if _, _, err := repo.Put(ctx, stamped(id, "tied "+id, "tied")); err != nil {
			t.Fatalf("Put %s: %v", id, err)
		}
		setCreatedAt(t, db, id, tie)
	}
	tied, err := repo.ListByTag(ctx, "tied", 10)
	if err != nil {
		t.Fatalf("ListByTag tied: %v", err)
	}
	if want := []string{"match-tag-2e", "match-tag-2f"}; !reflect.DeepEqual(ids(tied), want) {
		t.Errorf("tied rows = %v, want %v", ids(tied), want)
	}
}

// TestRepoByIDsOmitsMissing: the curated lookup returns the rows that exist and simply does
// not return the ids that are gone, so a list can be rendered without holes.
func TestRepoByIDsOmitsMissing(t *testing.T) {
	repo, _ := repoAndPool(t)
	ctx := context.Background()

	for _, id := range []string{"match-cur-1", "match-cur-2"} {
		if _, _, err := repo.Put(ctx, stamped(id, "curated "+id, "curated")); err != nil {
			t.Fatalf("Put %s: %v", id, err)
		}
	}
	if _, _, err := repo.Delete(ctx, "match-cur-2"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	rows, err := repo.ByIDs(ctx, []string{"match-cur-1", "match-cur-2", "match-cur-never-existed"})
	if err != nil {
		t.Fatalf("ByIDs: %v", err)
	}
	if want := []string{"match-cur-1"}; !reflect.DeepEqual(ids(rows), want) {
		t.Errorf("ByIDs = %v, want only %v", ids(rows), want)
	}

	empty, err := repo.ByIDs(ctx, nil)
	if err != nil {
		t.Fatalf("ByIDs(nil): %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("ByIDs(nil) = %v, want nothing", ids(empty))
	}
}

// TestRepoGetIgnoresMembership: Get is the producer's read and returns a recording whoever
// was in it; an unknown id is ErrNotFound.
func TestRepoGetIgnoresMembership(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	rec := fixture("match-get", []byte("replay get"), "player-a")
	if _, _, err := repo.Put(ctx, rec); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := repo.Get(ctx, rec.ID)
	if err != nil || got.SHA256 != rec.SHA256 || len(got.Players) != 1 {
		t.Errorf("Get = %+v, %v; want the stored recording", got, err)
	}
	if _, err := repo.Get(ctx, "match-absent"); !errors.Is(err, recording.ErrNotFound) {
		t.Errorf("Get(absent) = %v, want ErrNotFound", err)
	}
}
