package store_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

func tableCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name IN ('ops_maintenance','ops_update_cache','ops_audit','ops_update_gate')`).Scan(&n); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	return n
}

// TestMigrationUpDownUpLeavesTheSeedsAtDistinctRevisions is 02-ops-gates R55 and
// decision G5: the schema applies, rolls back cleanly, applies again, and every seeded
// document takes its revision from the sequence, so no two seeds and no later write can
// share one.
func TestMigrationUpDownUpLeavesTheSeedsAtDistinctRevisions(t *testing.T) {
	url := testdb.URL(t)
	testdb.WithLock(t, url, func(db *sql.DB) {
		g := testdb.Goose()
		if err := g.Up(db, "."); err != nil {
			t.Fatalf("up: %v", err)
		}
		if n := tableCount(t, db); n != 4 {
			t.Fatalf("after up: %d of the 4 tables", n)
		}
		if err := g.DownTo(db, ".", 0); err != nil {
			t.Fatalf("down: %v", err)
		}
		if n := tableCount(t, db); n != 0 {
			t.Fatalf("after down: %d tables remain", n)
		}
		var seq int
		if err := db.QueryRow(`SELECT count(*) FROM pg_class WHERE relname = 'ops_snapshot_revision'`).Scan(&seq); err != nil || seq != 0 {
			t.Fatalf("after down: the sequence remains (%d, %v)", seq, err)
		}
		if err := g.Up(db, "."); err != nil {
			t.Fatalf("up again: %v", err)
		}

		var mode, by string
		var revision, next int64
		if err := db.QueryRow(`SELECT mode, revision, updated_by FROM ops_maintenance WHERE id = 1`).Scan(&mode, &revision, &by); err != nil {
			t.Fatalf("seed row: %v", err)
		}
		if mode != "off" || revision != 1 || by != "system" {
			t.Errorf("seed = %s rev %d by %s, want off rev 1 by system", mode, revision, by)
		}

		// The update gate's seed is the empty list, and its revision is the next one
		// from the same sequence: a deployment that has never been asked to refuse
		// anybody says so, in its own revision rather than the maintenance row's.
		var gates, gateBy string
		var gateRevision int64
		if err := db.QueryRow(`SELECT gates::text, revision, updated_by FROM ops_update_gate WHERE id = 1`).Scan(&gates, &gateRevision, &gateBy); err != nil {
			t.Fatalf("update gate seed: %v", err)
		}
		if gates != "[]" || gateRevision != 2 || gateBy != "system" {
			t.Errorf("update gate seed = %s rev %d by %s, want [] rev 2 by system", gates, gateRevision, gateBy)
		}

		if err := db.QueryRow(`SELECT nextval('ops_snapshot_revision')`).Scan(&next); err != nil || next != 3 {
			t.Errorf("first nextval after the seeds = %d (%v), want 3", next, err)
		}
	})
}

// TestThereIsOnlyEverOneMaintenanceRow is R56: the primary key refuses a second row.
func TestThereIsOnlyEverOneMaintenanceRow(t *testing.T) {
	db, ctx := testdb.Open(t)
	_, err := db.Pool.Exec(ctx,
		`INSERT INTO ops_maintenance (id, mode, revision, updated_by) VALUES (2, 'off', nextval('ops_snapshot_revision'), 'test')`)
	if err == nil {
		t.Fatal("a second maintenance row was accepted")
	}
}
