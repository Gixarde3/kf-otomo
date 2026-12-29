package store_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// TestARestartMidWindowServesTheSameWindow is §15's "ops restart mid-window": the window
// is in Postgres, so a new process's first build serves the same revision and the same
// policy, and an enforcer holding the old snapshot sees nothing move. Five minutes into
// the window it still blocks, from the snapshot alone.
func TestARestartMidWindowServesTheSameWindow(t *testing.T) {
	db, ctx := testdb.Open(t)
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(ctx, `UPDATE ops_maintenance SET mode = 'off', block_login = false,
			starts_at = NULL, ends_at = NULL, exempt_classes = '{}', title = '{}', message = '{}',
			notice_id = NULL, updated_by = 'system' WHERE id = 1`)
	})
	if _, err := db.WriteMaintenance(ctx, writeFixture()); err != nil {
		t.Fatalf("WriteMaintenance: %v", err)
	}

	at := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	build := func() ([]byte, int64) {
		b := snapshot.NewBuilder(db, nil, func() time.Time { return at })
		if err := b.Rebuild(ctx); err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		built, _ := b.Current()
		raw, err := snapshot.Marshal(built.Snapshot, at)
		if err != nil {
			t.Fatal(err)
		}
		return raw, built.Snapshot.Revision
	}
	before, beforeRev := build()
	after, afterRev := build() // a new process: a new builder over the same database
	if afterRev != beforeRev || !bytes.Equal(before, after) {
		t.Fatalf("revision %d then %d; bodies equal %v", beforeRev, afterRev, bytes.Equal(before, after))
	}

	policy, err := gatepolicy.ParseSnapshot(after)
	if err != nil {
		t.Fatal(err)
	}
	inside := *writeFixture().StartsAt
	d := gatepolicy.Evaluate(policy, gatepolicy.Facts{Class: gatepolicy.ClassSessionWrite, Channel: "live", Now: inside.Add(5 * time.Minute)})
	if d.Kind != gatepolicy.Block || d.Reason != gatepolicy.ReasonMaintenance {
		t.Fatalf("inside the window after a restart: %+v", d)
	}
}
