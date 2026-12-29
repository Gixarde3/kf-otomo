package store_test

import (
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/store"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// TestReadAuditPagesNewestFirstAndFilters is the trail's read: newest first, a keyset
// cursor that neither repeats nor skips a row, and a filter by action.
func TestReadAuditPagesNewestFirstAndFilters(t *testing.T) {
	db, ctx := testdb.Open(t)
	if _, err := db.Pool.Exec(ctx, `DELETE FROM ops_audit`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Pool.Exec(ctx, `DELETE FROM ops_audit`) })
	for i, action := range []string{store.AuditAction, store.UpdateGateAuditAction, store.AuditAction, store.AuditAction} {
		if _, err := db.Pool.Exec(ctx,
			`INSERT INTO ops_audit (actor_id, actor_name, action, reason, before, after)
			 VALUES ('staff-1', 'Ada', $1, $2, '{}', '{"mode":"hard"}')`, action, "edit "+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}

	first, err := db.ReadAudit(ctx, store.AuditQuery{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 3 || first[0].Reason != "edit d" || first[2].Reason != "edit b" {
		t.Fatalf("first page %+v", first)
	}
	if string(first[0].After) != `{"mode": "hard"}` && string(first[0].After) != `{"mode":"hard"}` {
		t.Errorf("after image %s", first[0].After)
	}
	rest, err := db.ReadAudit(ctx, store.AuditQuery{Limit: 3, Before: first[2].ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 1 || rest[0].Reason != "edit a" {
		t.Fatalf("second page %+v", rest)
	}

	gates, err := db.ReadAudit(ctx, store.AuditQuery{Limit: 50, Action: store.UpdateGateAuditAction})
	if err != nil {
		t.Fatal(err)
	}
	if len(gates) != 1 || gates[0].Reason != "edit b" || gates[0].ActorName != "Ada" {
		t.Fatalf("filtered %+v", gates)
	}

	// The merged feed's filters: an actor by id or name, and a time range.
	if _, err := db.Pool.Exec(ctx, `INSERT INTO ops_audit (actor_id, actor_name, action, reason, before, after, at)
		VALUES ('staff-2', 'Bo', $1, 'old', '{}', '{}', now() - interval '2 days')`, store.AuditAction); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []string{"staff-2", "Bo"} {
		got, err := db.ReadAudit(ctx, store.AuditQuery{Limit: 50, Actor: actor})
		if err != nil || len(got) != 1 || got[0].Reason != "old" {
			t.Fatalf("actor %s: %+v %v", actor, got, err)
		}
	}
	dayAgo := time.Now().Add(-24 * time.Hour)
	recent, err := db.ReadAudit(ctx, store.AuditQuery{Limit: 50, From: &dayAgo})
	if err != nil || len(recent) != 4 {
		t.Fatalf("from a day ago: %d %v", len(recent), err)
	}
	older, err := db.ReadAudit(ctx, store.AuditQuery{Limit: 50, To: &dayAgo})
	if err != nil || len(older) != 1 || older[0].Reason != "old" {
		t.Fatalf("to a day ago: %+v %v", older, err)
	}
}
