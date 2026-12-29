package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/ext"
)

// extPlayerRow inserts a profile — the store refuses a write for a player without one — and
// removes the writes the test creates for it, so a reused test database does not carry them
// into another run. The profile's own ext goes with the profile.
func extPlayerRow(t *testing.T, db *DB) uuid.UUID {
	t.Helper()
	id := newPlayer(t, db, "ext-"+uuid.NewV7().String())
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from player_ext_write where player_id = $1", id.String())
	})
	return id
}

func extOf(t *testing.T, db *DB, player uuid.UUID) string {
	t.Helper()
	var got string
	if err := db.Pool.QueryRow(t.Context(),
		"select ext::text from player_profile where player_id = $1", player.String()).Scan(&got); err != nil {
		t.Fatalf("read ext: %v", err)
	}
	return got
}

// TestWriteExtRoundTrips is the first acceptance criterion: a valid value written through the
// store is what the profile read returns, and what a fresh profile starts as.
func TestWriteExtRoundTrips(t *testing.T) {
	db := testDB(t)
	player := extPlayerRow(t, db)

	// A profile created by POST /me/init starts empty, and reads as an empty object rather
	// than as null.
	p, err := db.GetProfile(t.Context(), player)
	if err != nil {
		t.Fatalf("GetProfile: %v", err)
	}
	if string(p.Ext) != "{}" {
		t.Fatalf("a fresh profile's ext = %s, want {}", p.Ext)
	}

	written := `{"elo":1200.5,"streak":3,"flags":["a","b"]}`
	out, err := db.WriteExt(t.Context(), ExtWrite{PlayerID: player, Ext: []byte(written), Key: "match-1"})
	if err != nil {
		t.Fatalf("WriteExt: %v", err)
	}
	if !out.Applied {
		t.Error("the first write was not applied")
	}

	p, err = db.GetProfile(t.Context(), player)
	if err != nil {
		t.Fatalf("GetProfile: %v", err)
	}
	// Postgres stores jsonb in its own canonical form (keys sorted, a space after each
	// colon), so the comparison is of the values and not of the bytes a caller sent.
	sameExt(t, p.Ext, written)
}

// sameExt compares two JSON values by content, because jsonb does not preserve the text a
// caller wrote.
func sameExt(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("the stored ext %s is not JSON: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("the expected ext %s is not JSON: %v", want, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("ext = %s, want %s", got, want)
	}
}

// TestWriteExtReplayAppliesOnce is the second: the key is the caller's name for the write, so a
// retried match result writes once, answers the value in force and says it did not apply.
func TestWriteExtReplayAppliesOnce(t *testing.T) {
	db := testDB(t)
	player := extPlayerRow(t, db)

	first, err := db.WriteExt(t.Context(), ExtWrite{
		PlayerID: player, Ext: []byte(`{"elo":1000}`), Key: "match-1"})
	if err != nil {
		t.Fatalf("the first write: %v", err)
	}
	if !first.Applied {
		t.Fatal("the first write was not applied")
	}

	// The same key, with a different value: the key says this is the write already applied,
	// so the stored value stands and nothing changes.
	second, err := db.WriteExt(t.Context(), ExtWrite{
		PlayerID: player, Ext: []byte(`{"elo":9999}`), Key: "match-1"})
	if err != nil {
		t.Fatalf("the replayed write: %v", err)
	}
	if second.Applied {
		t.Error("the replay reported applied")
	}
	if string(second.Ext) != `{"elo": 1000}` {
		t.Errorf("the replay answered %s, want the value the key wrote", second.Ext)
	}
	if got := extOf(t, db, player); got != `{"elo": 1000}` {
		t.Errorf("the row holds %s, want the first write left alone", got)
	}
	var claims int
	if err := db.Pool.QueryRow(t.Context(),
		"select count(*) from player_ext_write where player_id = $1", player.String()).Scan(&claims); err != nil {
		t.Fatalf("count writes: %v", err)
	}
	if claims != 1 {
		t.Errorf("%d claims for one key, want 1", claims)
	}

	// A second key is a second write, and it applies.
	third, err := db.WriteExt(t.Context(), ExtWrite{
		PlayerID: player, Ext: []byte(`{"elo":1500}`), Key: "match-2"})
	if err != nil {
		t.Fatalf("the second key's write: %v", err)
	}
	if !third.Applied {
		t.Error("a new key did not apply")
	}
}

// TestWriteExtMergesOnlyTheFieldsItSends: merge is how two callers that know different facts
// about one player both write without erasing each other.
func TestWriteExtMergesOnlyTheFieldsItSends(t *testing.T) {
	db := testDB(t)
	player := extPlayerRow(t, db)

	if _, err := db.WriteExt(t.Context(), ExtWrite{
		PlayerID: player, Ext: []byte(`{"elo":1200,"streak":3}`), Key: "match-1"}); err != nil {
		t.Fatalf("the first write: %v", err)
	}
	if _, err := db.WriteExt(t.Context(), ExtWrite{
		PlayerID: player, Ext: []byte(`{"streak":4}`), Key: "match-2", Merge: true}); err != nil {
		t.Fatalf("the merge: %v", err)
	}
	if got := extOf(t, db, player); got != `{"elo": 1200, "streak": 4}` {
		t.Errorf("after the merge the row holds %s, want the rating kept and the streak raised", got)
	}
}

// TestWriteExtRefusesAPlayerWithNoProfile: the error a foreign key would have produced, said
// in a way the caller can act on.
func TestWriteExtRefusesAPlayerWithNoProfile(t *testing.T) {
	db := testDB(t)
	_, err := db.WriteExt(t.Context(), ExtWrite{
		PlayerID: uuid.NewV7(), Ext: []byte(`{}`), Key: "match-1"})
	if !errors.Is(err, ErrExtPlayerNotFound) {
		t.Fatalf("WriteExt for a player with no profile = %v, want ErrExtPlayerNotFound", err)
	}
}

// TestExtColumnRefusesWhatTheStoreWouldNotWrite states the column's constraints for a writer
// that skipped both validation and the store: an ext is an object, and it is capped. The cap is
// on the JSON text, so a value that is over it is refused whatever its keys are.
func TestExtColumnRefusesWhatTheStoreWouldNotWrite(t *testing.T) {
	db := testDB(t)
	player := extPlayerRow(t, db)

	if _, err := db.Pool.Exec(t.Context(),
		"update player_profile set ext = $2::jsonb where player_id = $1",
		player.String(), `[1,2,3]`); err == nil {
		t.Error("the column accepted an array; CHECK player_profile_ext_object is missing")
	}

	big := `{"blob":"` + strings.Repeat("a", ext.MaxBytes+1) + `"}`
	if _, err := db.Pool.Exec(t.Context(),
		"update player_profile set ext = $2::jsonb where player_id = $1",
		player.String(), big); err == nil {
		t.Error("the column accepted a value over the cap; CHECK player_profile_ext_size is missing")
	}

	// And the store says so as a caller's mistake rather than as a database failure.
	_, err := db.WriteExt(t.Context(), ExtWrite{
		PlayerID: player, Ext: []byte(big), Key: "match-big"})
	if !errors.Is(err, ErrExtTooLarge) {
		t.Fatalf("WriteExt with a value over the cap = %v, want ErrExtTooLarge", err)
	}
}

// TestReconcileAgainstPostgres is the half of the flag a fake cannot prove: with it off the
// table gains no index, and with it on the declared one exists by its derived name.
func TestReconcileAgainstPostgres(t *testing.T) {
	db := testDB(t)
	doc, err := ext.Parse([]byte(`{"schema":{"type":"object","additionalProperties":false,
		"properties":{"elo":{"type":"number"}}},
		"indexes":[{"path":"elo","type":"number"}]}`))
	if err != nil {
		t.Fatalf("parse the document: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), "drop index if exists player_profile_ext_elo_idx")
	})

	// Off: the declared index is not created.
	off := ext.NewReconciler(db.Pool, ext.PlayerProfile, false, nil)
	if err := off.Reconcile(t.Context(), doc); err != nil {
		t.Fatalf("the off reconcile: %v", err)
	}
	if extIndexExists(t, db, "player_profile_ext_elo_idx") {
		t.Fatal("SESSION_EXT_INDEXES off still created the index")
	}

	// On: it is.
	on := ext.NewReconciler(db.Pool, ext.PlayerProfile, true, nil)
	if err := on.Reconcile(t.Context(), doc); err != nil {
		t.Fatalf("the on reconcile: %v", err)
	}
	if !extIndexExists(t, db, "player_profile_ext_elo_idx") {
		t.Fatal("SESSION_EXT_INDEXES on did not create the declared index")
	}

	// And undoing the declaration undoes the index, which is the reconcile half that matters
	// when a game drops a field.
	none, err := ext.Parse([]byte(`{"schema":{"type":"object","additionalProperties":false,
		"properties":{"elo":{"type":"number"}}}}`))
	if err != nil {
		t.Fatalf("parse the document without indexes: %v", err)
	}
	if err := on.Reconcile(t.Context(), none); err != nil {
		t.Fatalf("the reconcile that withdraws the index: %v", err)
	}
	if extIndexExists(t, db, "player_profile_ext_elo_idx") {
		t.Error("the index outlived its declaration")
	}
}

func extIndexExists(t *testing.T, db *DB, name string) bool {
	t.Helper()
	var exists bool
	if err := db.Pool.QueryRow(t.Context(),
		"select exists (select 1 from pg_indexes where schemaname = current_schema() and indexname = $1)",
		name).Scan(&exists); err != nil {
		t.Fatalf("look up index %s: %v", name, err)
	}
	return exists
}
