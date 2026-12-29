package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"uuid"
)

// freshLoadoutPlayer returns a player id with no loadout, and removes whatever the test
// stores for it, so a reused test database never carries rows from an earlier run.
func freshLoadoutPlayer(t *testing.T, db *DB) uuid.UUID {
	t.Helper()
	id := uuid.NewV7()
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from player_loadout where player_id = $1", id.String())
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from audit_log where target = $1", id.String())
	})
	return id
}

// loadoutDoc builds a loadout document naming its own revision, so a test can submit a
// revision that disagrees with the one the store will assign.
func loadoutDoc(revision int, primary string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"schema_version":1,"revision":%d,"identity":{},"slots":{"primary":%q},"stats":{}}`,
		revision, primary))
}

// sameJSON compares two JSON documents by content. Postgres stores jsonb in its own
// normal form, so key order and whitespace are not preserved.
func sameJSON(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("stored document is not JSON: %v (%s)", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("expected document is not JSON: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("document = %s, want %s", got, want)
	}
}

func TestGetLoadoutMissing(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)

	if _, err := db.GetLoadout(t.Context(), id, 1); !errors.Is(err, ErrLoadoutNotFound) {
		t.Errorf("err = %v, want ErrLoadoutNotFound", err)
	}
}

// TestFirstSaveWritesRevisionOne: expected revision 0 means "no loadout yet". The stored
// revision is 1, and the revision the caller wrote inside the document is replaced.
func TestFirstSaveWritesRevisionOne(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)

	saved, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(99, "short_bow"))
	if err != nil {
		t.Fatal(err)
	}
	if saved.Revision != 1 {
		t.Errorf("revision = %d, want 1", saved.Revision)
	}
	sameJSON(t, saved.Document, string(loadoutDoc(1, "short_bow")))

	got, err := db.GetLoadout(t.Context(), id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 1 {
		t.Errorf("read back revision = %d, want 1", got.Revision)
	}
	sameJSON(t, got.Document, string(loadoutDoc(1, "short_bow")))
}

func TestEachSaveAddsOneToTheRevision(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)

	if _, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "short_bow")); err != nil {
		t.Fatal(err)
	}
	second, err := db.PutLoadout(t.Context(), id, 1, 1, loadoutDoc(1, "dagger"))
	if err != nil {
		t.Fatal(err)
	}
	if second.Revision != 2 {
		t.Errorf("revision = %d, want 2", second.Revision)
	}
	sameJSON(t, second.Document, string(loadoutDoc(2, "dagger")))
}

// TestStaleWriteIsRefusedWithTheCurrentDocument is the ticket's "stale write" case: the
// write changes nothing, and the error carries what is stored so the client can start
// again from it.
func TestStaleWriteIsRefusedWithTheCurrentDocument(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)
	for rev := 0; rev < 2; rev++ {
		if _, err := db.PutLoadout(t.Context(), id, 1, rev, loadoutDoc(rev, fmt.Sprintf("item_%d", rev+1))); err != nil {
			t.Fatal(err)
		}
	}
	// The loadout is now at revision 2. This writer still holds revision 1.
	_, err := db.PutLoadout(t.Context(), id, 1, 1, loadoutDoc(1, "late"))

	var conflict *LoadoutConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want a *LoadoutConflictError", err)
	}
	if conflict.Current.Revision != 2 {
		t.Errorf("current revision = %d, want 2", conflict.Current.Revision)
	}
	sameJSON(t, conflict.Current.Document, string(loadoutDoc(2, "item_2")))

	got, err := db.GetLoadout(t.Context(), id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 {
		t.Errorf("the stale write changed the revision to %d", got.Revision)
	}
	sameJSON(t, got.Document, string(loadoutDoc(2, "item_2")))
}

// TestFirstSaveLosesToAnExistingLoadout: a client that thinks there is no loadout, when
// there is one, must not overwrite it.
func TestFirstSaveLosesToAnExistingLoadout(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)
	if _, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "first")); err != nil {
		t.Fatal(err)
	}

	_, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "second"))

	var conflict *LoadoutConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want a *LoadoutConflictError", err)
	}
	sameJSON(t, conflict.Current.Document, string(loadoutDoc(1, "first")))
}

// TestSaveAgainstAMissingRowIsNotFound: naming revision 3 for a loadout that does not
// exist is not a conflict with anything.
func TestSaveAgainstAMissingRowIsNotFound(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)

	if _, err := db.PutLoadout(t.Context(), id, 1, 3, loadoutDoc(3, "x")); !errors.Is(err, ErrLoadoutNotFound) {
		t.Errorf("err = %v, want ErrLoadoutNotFound", err)
	}
	if _, err := db.GetLoadout(t.Context(), id, 1); !errors.Is(err, ErrLoadoutNotFound) {
		t.Errorf("the failed save created a row: err = %v", err)
	}
}

func TestSchemaVersionsAreStoredSeparately(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)

	if _, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "v1")); err != nil {
		t.Fatal(err)
	}
	v2, err := db.PutLoadout(t.Context(), id, 2, 0, loadoutDoc(0, "v2"))
	if err != nil {
		t.Fatal(err)
	}
	if v2.Revision != 1 {
		t.Errorf("version 2 started at revision %d, want its own 1", v2.Revision)
	}
	v1, err := db.GetLoadout(t.Context(), id, 1)
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, v1.Document, string(loadoutDoc(1, "v1")))
}

func TestOnlyAJSONObjectIsStored(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)

	for _, doc := range []string{`[1,2]`, `"text"`, `7`, `null`} {
		_, err := db.PutLoadout(t.Context(), id, 1, 0, json.RawMessage(doc))
		if err == nil {
			t.Errorf("%s was stored", doc)
			continue
		}
		var conflict *LoadoutConflictError
		if errors.As(err, &conflict) || errors.Is(err, ErrLoadoutNotFound) {
			t.Errorf("%s: err = %v, want a plain failure", doc, err)
		}
	}
	if _, err := db.GetLoadout(t.Context(), id, 1); !errors.Is(err, ErrLoadoutNotFound) {
		t.Errorf("a rejected document left a row: err = %v", err)
	}
}

// TestConcurrentSavesHaveOneWinner is the ticket's "two concurrent writes produce one
// winner": ten writers all hold revision 1; one lands, nine are told they are stale, and
// the stored document is the winner's.
func TestConcurrentSavesHaveOneWinner(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)
	if _, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "start")); err != nil {
		t.Fatal(err)
	}

	const writers = 10
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		errs  = make([]error, writers)
	)
	for i := range writers {
		wg.Go(func() {
			<-start
			_, errs[i] = db.PutLoadout(t.Context(), id, 1, 1, loadoutDoc(1, fmt.Sprintf("writer_%d", i)))
		})
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, err := range errs {
		var conflict *LoadoutConflictError
		switch {
		case err == nil:
			if winner != -1 {
				t.Errorf("writers %d and %d both succeeded", winner, i)
			}
			winner = i
		case errors.As(err, &conflict):
		default:
			t.Errorf("writer %d: %v", i, err)
		}
	}
	if winner == -1 {
		t.Fatal("no writer succeeded")
	}

	got, err := db.GetLoadout(t.Context(), id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 {
		t.Errorf("revision = %d, want 2 (exactly one write landed)", got.Revision)
	}
	sameJSON(t, got.Document, string(loadoutDoc(2, fmt.Sprintf("writer_%d", winner))))
}

// TestConcurrentFirstSavesHaveOneWinner: the same race when no row exists yet.
func TestConcurrentFirstSavesHaveOneWinner(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)

	const writers = 10
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		errs  = make([]error, writers)
	)
	for i := range writers {
		wg.Go(func() {
			<-start
			_, errs[i] = db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, fmt.Sprintf("writer_%d", i)))
		})
	}
	close(start)
	wg.Wait()

	wins := 0
	for i, err := range errs {
		var conflict *LoadoutConflictError
		switch {
		case err == nil:
			wins++
		case errors.As(err, &conflict):
			if conflict.Current.Revision != 1 {
				t.Errorf("writer %d saw revision %d, want 1", i, conflict.Current.Revision)
			}
		default:
			t.Errorf("writer %d: %v", i, err)
		}
	}
	if wins != 1 {
		t.Errorf("%d first saves succeeded, want exactly 1", wins)
	}
}

// loadoutAudit returns the audit rows written for one player's loadout, oldest first, with
// each row's details decoded.
func loadoutAudit(t *testing.T, db *DB, player uuid.UUID) ([]AuditRecord, []map[string]any) {
	t.Helper()
	rows := auditFor(t, db, player.String())
	// ListAudit is newest first; the test reads better in the order things happened.
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	details := make([]map[string]any, len(rows))
	for i, r := range rows {
		if err := json.Unmarshal(r.Details, &details[i]); err != nil {
			t.Fatalf("audit details are not JSON: %v (%s)", err, r.Details)
		}
	}
	return rows, details
}

func TestEverySaveThatLandsIsAudited(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)
	if _, _, err := db.InitProfile(t.Context(), id, func() string { return "Mira" }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from player_profile where player_id = $1", id.String())
	})

	if _, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "short_bow")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PutLoadout(t.Context(), id, 1, 1, loadoutDoc(1, "long_bow")); err != nil {
		t.Fatal(err)
	}

	rows, details := loadoutAudit(t, db, id)
	if len(rows) != 2 {
		t.Fatalf("%d audit rows after two saves, want 2: %+v", len(rows), rows)
	}
	for i, want := range []struct{ revision, previous float64 }{{1, 0}, {2, 1}} {
		r := rows[i]
		if r.Action != ActionLoadoutSave || r.ActorID != id.String() || r.ActorName != "Mira" {
			t.Errorf("row %d = %+v, want %s by %s (Mira)", i, r, ActionLoadoutSave, id)
		}
		if details[i]["revision"] != want.revision || details[i]["previous_revision"] != want.previous || details[i]["schema_version"] != float64(1) {
			t.Errorf("row %d details = %v, want revision %v after %v in schema version 1", i, details[i], want.revision, want.previous)
		}
		if _, copied := details[i]["document"]; copied {
			t.Errorf("row %d copied the document into the audit log", i)
		}
	}
}

func TestARefusedSaveIsNotAudited(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)
	if _, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "short_bow")); err != nil {
		t.Fatal(err)
	}

	var conflict *LoadoutConflictError
	if _, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "dagger")); !errors.As(err, &conflict) {
		t.Fatalf("second first-save = %v, want a conflict", err)
	}
	if _, err := db.PutLoadout(t.Context(), id, 1, 5, loadoutDoc(5, "dagger")); !errors.As(err, &conflict) {
		t.Fatalf("stale save = %v, want a conflict", err)
	}
	missing := freshLoadoutPlayer(t, db)
	if _, err := db.PutLoadout(t.Context(), missing, 1, 3, loadoutDoc(3, "dagger")); !errors.Is(err, ErrLoadoutNotFound) {
		t.Fatalf("save against a missing loadout = %v, want ErrLoadoutNotFound", err)
	}

	if rows, _ := loadoutAudit(t, db, id); len(rows) != 1 {
		t.Errorf("%d audit rows after one save and two refusals, want 1", len(rows))
	}
	if rows, _ := loadoutAudit(t, db, missing); len(rows) != 0 {
		t.Errorf("a refused save wrote %d audit rows", len(rows))
	}
}

func TestAPlayerWithoutAProfileIsStillAudited(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db) // no profile created

	if _, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "short_bow")); err != nil {
		t.Fatal(err)
	}
	rows, _ := loadoutAudit(t, db, id)
	if len(rows) != 1 || rows[0].ActorID != id.String() || rows[0].ActorName != anonymousActorName {
		t.Errorf("audit rows = %+v, want one by %s named %q", rows, id, anonymousActorName)
	}
}

func TestExpireLoadoutRemovesOnlyALoadoutThatIsOldEnough(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)
	saved, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "short_bow"))
	if err != nil {
		t.Fatal(err)
	}

	// A cutoff before the save: the loadout is newer than that, so it stays.
	gone, err := db.ExpireLoadout(t.Context(), id, 1, saved.UpdatedAt.Add(-time.Minute))
	if err != nil || gone {
		t.Fatalf("ExpireLoadout with an early cutoff = %v, %v; want false, nil", gone, err)
	}
	if _, err := db.GetLoadout(t.Context(), id, 1); err != nil {
		t.Fatalf("the loadout was removed by an expiry that should not have reached it: %v", err)
	}

	// A cutoff at the save time: old enough, so it goes.
	gone, err = db.ExpireLoadout(t.Context(), id, 1, saved.UpdatedAt)
	if err != nil || !gone {
		t.Fatalf("ExpireLoadout at the save time = %v, %v; want true, nil", gone, err)
	}
	if _, err := db.GetLoadout(t.Context(), id, 1); !errors.Is(err, ErrLoadoutNotFound) {
		t.Fatalf("read after the expiry = %v, want ErrLoadoutNotFound", err)
	}

	// Nothing left to expire.
	if gone, err := db.ExpireLoadout(t.Context(), id, 1, saved.UpdatedAt.Add(time.Hour)); err != nil || gone {
		t.Fatalf("second ExpireLoadout = %v, %v; want false, nil", gone, err)
	}
}

func TestAfterAnExpiryTheFirstSaveIsRevisionOneAgain(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)
	db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "short_bow"))
	second, err := db.PutLoadout(t.Context(), id, 1, 1, loadoutDoc(1, "long_bow"))
	if err != nil || second.Revision != 2 {
		t.Fatalf("second save = %+v, %v", second, err)
	}
	if gone, err := db.ExpireLoadout(t.Context(), id, 1, second.UpdatedAt); err != nil || !gone {
		t.Fatalf("ExpireLoadout = %v, %v", gone, err)
	}

	fresh, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "dagger"))
	if err != nil || fresh.Revision != 1 {
		t.Fatalf("first save after the expiry = %+v, %v; want revision 1", fresh, err)
	}
}

func TestAnExpiryIsAuditedBySession(t *testing.T) {
	db := testDB(t)
	id := freshLoadoutPlayer(t, db)
	saved, err := db.PutLoadout(t.Context(), id, 1, 0, loadoutDoc(0, "short_bow"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExpireLoadout(t.Context(), id, 1, saved.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	// A call that removes nothing writes nothing.
	if _, err := db.ExpireLoadout(t.Context(), id, 1, saved.UpdatedAt); err != nil {
		t.Fatal(err)
	}

	rows, details := loadoutAudit(t, db, id)
	if len(rows) != 2 || rows[0].Action != ActionLoadoutSave || rows[1].Action != ActionLoadoutExpire {
		t.Fatalf("audit rows = %+v, want a save then one expiry", rows)
	}
	if rows[1].ActorID != systemActorID || rows[1].ActorName != systemActorName {
		t.Errorf("the expiry was recorded as %s / %s, want %s / %s", rows[1].ActorID, rows[1].ActorName, systemActorID, systemActorName)
	}
	if details[1]["revision"] != float64(1) || details[1]["schema_version"] != float64(1) || details[1]["last_saved"] == nil {
		t.Errorf("expiry details = %v, want the revision, schema version and last save time", details[1])
	}
}
