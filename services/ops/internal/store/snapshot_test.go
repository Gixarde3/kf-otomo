package store_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// TestReadSnapshotOnAFreshSchemaIsTheSeed: off, no channel, no operator gate (G6), and
// the top-level revision is the greatest of the seeded documents - which is the update
// gate's, because its migration seeds after the maintenance row.
func TestReadSnapshotOnAFreshSchemaIsTheSeed(t *testing.T) {
	db, ctx := testdb.Open(t)
	if _, err := db.Pool.Exec(ctx, `DELETE FROM ops_update_cache`); err != nil {
		t.Fatal(err)
	}
	s, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	if s.Maintenance.Mode != "off" || len(s.Update.Channels) != 0 || len(s.Update.Gates) != 0 {
		t.Errorf("fresh snapshot = mode %s channels %d gates %d",
			s.Maintenance.Mode, len(s.Update.Channels), len(s.Update.Gates))
	}
	if s.Revision < s.Maintenance.Revision {
		t.Errorf("snapshot revision %d is behind the maintenance revision %d", s.Revision, s.Maintenance.Revision)
	}
}

// TestReadSnapshotTakesTheNewestRevisionAndKeepsNullClientUpdates covers G5 and R5
// against Postgres: a cache row written with nextval moves the top-level revision, and a
// release without a block reads back as client_update null.
func TestReadSnapshotTakesTheNewestRevisionAndKeepsNullClientUpdates(t *testing.T) {
	db, ctx := testdb.Open(t)
	t.Cleanup(func() { _, _ = db.Pool.Exec(ctx, `DELETE FROM ops_update_cache`) })
	if _, err := db.Pool.Exec(ctx, `DELETE FROM ops_update_cache`); err != nil {
		t.Fatal(err)
	}
	var rev int64
	if err := db.Pool.QueryRow(ctx,
		`INSERT INTO ops_update_cache (channel, release_id, manifest_etag, min_client_version, client_update, synced_at, source, revision)
		 VALUES ('live', 42, '"9f2c"', '1.4.0', NULL, now(), 'poll', nextval('ops_snapshot_revision'))
		 RETURNING revision`).Scan(&rev); err != nil {
		t.Fatalf("insert cache row: %v", err)
	}
	s, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	if s.Revision != rev || s.Revision <= s.Maintenance.Revision {
		t.Errorf("revision %d, want the cache row's %d (maintenance %d)", s.Revision, rev, s.Maintenance.Revision)
	}
	live, ok := s.Update.Channels["live"]
	if !ok || string(live.ClientUpdate) != "null" || live.ReleaseID != 42 {
		t.Errorf("live = %+v (present %v), want release 42 with client_update null", live, ok)
	}
}

// TestTwoReadsOfOnePolicyAreTheSameBytes is R58 against Postgres.
func TestTwoReadsOfOnePolicyAreTheSameBytes(t *testing.T) {
	db, ctx := testdb.Open(t)
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	var out [2][]byte
	for i := range out {
		s, err := db.ReadSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if out[i], err = snapshot.Marshal(s, now); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(out[0], out[1]) {
		t.Errorf("two reads differ:\n%s\n%s", out[0], out[1])
	}
}
