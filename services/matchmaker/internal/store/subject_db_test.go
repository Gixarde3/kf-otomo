package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

func subjExec(t *testing.T, db *store.DB, sql string, args ...any) {
	t.Helper()
	if _, err := db.Pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func subjCount(t *testing.T, db *store.DB, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// TestSubjectExportAndEraseTouchOnlyThePlayersRosterRows: the export lists every match the player
// was formed into or registered on; the erasure removes them from both rosters, leaves the other
// player and the match itself, and a second erasure removes nothing.
func TestSubjectExportAndEraseTouchOnlyThePlayersRosterRows(t *testing.T) {
	db, ctx := testdb.Open(t)
	match, party, gone, stays := uuid.NewV7().String(), uuid.NewV7().String(), uuid.NewV7().String(), uuid.NewV7().String()
	solo := uuid.NewV7().String()
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM match WHERE match_id = $1::uuid`, match)
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM match_record WHERE match_id = ANY($1::uuid[])`, []string{match, solo})
	})
	subjExec(t, db, `INSERT INTO match (match_id, pool_id, settings_key, status, player_count, transport, region)
		VALUES ($1::uuid, 'pool.duo', 'k', 'reserving', 2, 'websocket', 'default')`, match)
	subjExec(t, db, `INSERT INTO match_player (match_id, party_id, player_id) VALUES ($1::uuid, $2::uuid, $3::uuid), ($1::uuid, $2::uuid, $4::uuid)`, match, party, gone, stays)
	subjExec(t, db, `INSERT INTO match_record (match_id, source) VALUES ($1::uuid, 'allocator')`, match)
	subjExec(t, db, `INSERT INTO match_record_player (match_id, player_id) VALUES ($1::uuid, $2::uuid), ($1::uuid, $3::uuid)`, match, gone, stays)
	// An ended match registered with this player alone, its claim not yet sent.
	subjExec(t, db, `INSERT INTO match_record (match_id, source, ended_at) VALUES ($1::uuid, 'allocator', now())`, solo)
	subjExec(t, db, `INSERT INTO match_record_player (match_id, player_id) VALUES ($1::uuid, $2::uuid)`, solo, gone)

	got, err := db.ExportSubject(ctx, gone)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.FormedMatches) != 1 || got.FormedMatches[0].MatchID != match || got.FormedMatches[0].PartyID != party ||
		len(got.RegisteredMatches) != 2 || got.RegisteredMatches[0].Source != "allocator" {
		t.Fatalf("export = %+v", got)
	}
	if _, err := json.Marshal(got); err != nil {
		t.Fatal(err)
	}

	actions, err := db.EraseSubject(ctx, gone)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]int64{}
	for _, a := range actions {
		rows[a.Table] = a.Rows
	}
	if rows["match_player"] != 1 || rows["match_record_player"] != 2 || rows["match_record"] != 1 {
		t.Fatalf("erase = %+v", actions)
	}
	// The emptied, unclaimed record is gone (nobody to pay); the shared one stays.
	if subjCount(t, db, `SELECT count(*) FROM match_record WHERE match_id = $1::uuid`, solo) != 0 ||
		subjCount(t, db, `SELECT count(*) FROM match_record WHERE match_id = $1::uuid`, match) != 1 {
		t.Fatal("the wrong registered records were removed")
	}
	if n := subjCount(t, db, `SELECT count(*) FROM match_player WHERE match_id = $1::uuid`, match); n != 1 {
		t.Fatalf("%d roster rows left, want the other player's", n)
	}
	if n := subjCount(t, db, `SELECT count(*) FROM match WHERE match_id = $1::uuid`, match); n != 1 {
		t.Fatal("the match itself was removed")
	}

	again, err := db.EraseSubject(ctx, gone)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range again {
		if a.Rows != 0 {
			t.Errorf("second erase removed %d from %s", a.Rows, a.Table)
		}
	}
	empty, err := db.ExportSubject(ctx, gone)
	if err != nil || len(empty.FormedMatches) != 0 || len(empty.RegisteredMatches) != 0 || empty.FormedMatches == nil {
		t.Fatalf("export after erase = %+v, %v", empty, err)
	}
}

// TestRetentionSweepsOnlyFinishedHistoryAndSkipsUnderAnotherCopysLock.
func TestRetentionSweepsOnlyFinishedHistoryAndSkipsUnderAnotherCopysLock(t *testing.T) {
	db, ctx := testdb.Open(t)
	old := time.Now().Add(-200 * 24 * time.Hour)
	ended, live, claimed, owed := uuid.NewV7().String(), uuid.NewV7().String(), uuid.NewV7().String(), uuid.NewV7().String()
	entry, party := uuid.NewV7().String(), uuid.NewV7().String()
	t.Cleanup(func() {
		ctx := context.Background()
		for _, id := range []string{ended, live} {
			_, _ = db.Pool.Exec(ctx, `DELETE FROM match WHERE match_id = $1::uuid`, id)
		}
		for _, id := range []string{claimed, owed} {
			_, _ = db.Pool.Exec(ctx, `DELETE FROM match_record WHERE match_id = $1::uuid`, id)
		}
		_, _ = db.Pool.Exec(ctx, `DELETE FROM queue_entry WHERE entry_id = $1::uuid`, entry)
	})
	subjExec(t, db, `INSERT INTO match (match_id, pool_id, settings_key, status, player_count, transport, region, failure_reason, created_at, ended_at)
		VALUES ($1::uuid, 'p', 'k', 'abandoned', 1, 'websocket', 'default', 'test', $2, $2)`, ended, old)
	subjExec(t, db, `INSERT INTO match (match_id, pool_id, settings_key, status, player_count, transport, region, created_at)
		VALUES ($1::uuid, 'p', 'k', 'reserving', 1, 'websocket', 'default', $2)`, live, old)
	subjExec(t, db, `INSERT INTO match_player (match_id, party_id, player_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`, ended, party, uuid.NewV7())
	subjExec(t, db, `INSERT INTO queue_entry (entry_id, ticket_id, party_id, pool_id, settings_key, party_size, status, enqueued_at, ended_at, end_reason)
		VALUES ($1::uuid, $1, $2::uuid, 'p', 'k', 1, 'cancelled', $3, $3, 'test')`, entry, party, old)
	subjExec(t, db, `INSERT INTO match_record (match_id, source, registered_at, ended_at, claimed_at) VALUES ($1::uuid, 'a', $2, $2, $2)`, claimed, old)
	// Owed, and kept unclaimable so another package's claim sweep cannot take it mid-test.
	subjExec(t, db, `INSERT INTO match_record (match_id, source, registered_at, ended_at, claim_retry_at) VALUES ($1::uuid, 'a', $2, $2, now() + interval '1 day')`, owed, old)
	subjExec(t, db, `INSERT INTO match_record_player (match_id, player_id) VALUES ($1::uuid, $2::uuid)`, owed, uuid.NewV7())
	r := store.Retention{Matches: 90 * 24 * time.Hour, QueueEntries: 30 * 24 * time.Hour, MatchRecords: 90 * 24 * time.Hour}

	// Another copy holds the lock.
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, store.RetentionLockKey); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := db.SweepRetention(ctx, r, time.Now()); err != nil || ran {
		t.Fatalf("sweep under another copy's lock: ran %v, %v", ran, err)
	}
	_ = tx.Rollback(ctx)

	if _, ran, err := db.SweepRetention(ctx, r, time.Now()); err != nil || !ran {
		t.Fatalf("sweep: ran %v, %v", ran, err)
	}
	if subjCount(t, db, `SELECT count(*) FROM match WHERE match_id = $1::uuid`, ended) != 0 ||
		subjCount(t, db, `SELECT count(*) FROM match_player WHERE match_id = $1::uuid`, ended) != 0 {
		t.Error("an old abandoned match and its roster were kept")
	}
	if subjCount(t, db, `SELECT count(*) FROM match WHERE match_id = $1::uuid`, live) != 1 {
		t.Error("a match that has not ended was swept")
	}
	if subjCount(t, db, `SELECT count(*) FROM queue_entry WHERE entry_id = $1::uuid`, entry) != 0 {
		t.Error("an old cancelled queue entry was kept")
	}
	if subjCount(t, db, `SELECT count(*) FROM match_record WHERE match_id = $1::uuid`, claimed) != 0 {
		t.Error("an old claimed record was kept")
	}
	if subjCount(t, db, `SELECT count(*) FROM match_record WHERE match_id = $1::uuid`, owed) != 1 {
		t.Error("a record whose claim is still owed was swept")
	}
}
