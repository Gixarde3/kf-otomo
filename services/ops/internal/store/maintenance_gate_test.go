package store_test

import (
	"errors"
	"testing"

	"github.com/otomo-live/otomo/services/ops/internal/store"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// R48 and R49 against Postgres: If-Match is checked under the row lock, an identical
// write changes nothing, and the notice id is stored with the record.
func TestMaintenanceWriteChecksTheRevisionAndSkipsAnIdenticalWrite(t *testing.T) {
	db, ctx := testdb.Open(t)
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(ctx, `UPDATE ops_maintenance SET mode = 'off', block_login = false,
			starts_at = NULL, ends_at = NULL, exempt_classes = '{}', title = '{}', message = '{}',
			notice_id = NULL, updated_by = 'system' WHERE id = 1`)
	})
	audits := func() int {
		t.Helper()
		var n int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	before, err := db.ReadMaintenance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w := writeFixture()
	w.NoticeID = "ntc_20261028_abc123"
	stale := before.Revision - 1
	w.IfRevision = &stale
	_, err = db.WriteMaintenance(ctx, w)
	var staleErr *store.StaleRevisionError
	if !errors.As(err, &staleErr) || staleErr.Current != before.Revision {
		t.Fatalf("a stale If-Match = %v, want StaleRevisionError at %d", err, before.Revision)
	}
	if now, _ := db.ReadMaintenance(ctx); now.Revision != before.Revision {
		t.Fatal("a stale write moved the revision")
	}

	w.IfRevision = &before.Revision
	first, err := db.WriteMaintenance(ctx, w)
	if err != nil {
		t.Fatalf("a current If-Match: %v", err)
	}
	if first.Revision <= before.Revision || first.NoticeID == nil || *first.NoticeID != "ntc_20261028_abc123" {
		t.Fatalf("written row = revision %d notice %v", first.Revision, first.NoticeID)
	}

	auditsBefore := audits()
	again := writeFixture()
	again.NoticeID = w.NoticeID
	again.ExemptClasses = []string{"patch.read", "session.read"} // the same set, another order
	again.ActorID = "staff-8"
	same, err := db.WriteMaintenance(ctx, again)
	if err != nil {
		t.Fatalf("identical write: %v", err)
	}
	if same.Revision != first.Revision || audits() != auditsBefore {
		t.Errorf("an identical write moved the revision to %d (from %d) or audited", same.Revision, first.Revision)
	}

	again.NoticeID = ""
	cleared, err := db.WriteMaintenance(ctx, again)
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Revision == first.Revision || cleared.NoticeID != nil || audits() != auditsBefore+1 {
		t.Errorf("a changed notice id = revision %d notice %v", cleared.Revision, cleared.NoticeID)
	}
}
