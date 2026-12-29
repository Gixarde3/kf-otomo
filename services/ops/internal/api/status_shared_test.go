package api_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// TestStatusOnOneCopyReportsPollsAnotherCopyServed is design/38-replica-audit.md's ops
// finding: two copies of ops share Postgres, every enforcer poll reaches copy A, and copy
// B's /status still reports them, applied once every fresh enforcer holds the revision.
// Before the record was shared, B said no enforcer had been seen.
func TestStatusOnOneCopyReportsPollsAnotherCopyServed(t *testing.T) {
	db, ctx := testdb.Open(t)
	wipe := func() {
		if _, err := db.Pool.Exec(ctx, `DELETE FROM ops_enforcer_seen WHERE instance IN ('gw-1', 's-1')`); err != nil {
			t.Fatal(err)
		}
	}
	wipe()
	t.Cleanup(wipe)

	seenA, seenB := enforcers.NewShared(db, nil), enforcers.NewShared(db, nil)
	a := newOpsFixtureSeen(t, servedSnapshot(), opsNow, seenA)
	b := newOpsFixtureSeen(t, servedSnapshot(), opsNow, seenB)

	_, p := b.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if p["applied"] != false || p["applied_reason"] != "no_enforcers_seen" {
		t.Fatalf("before any poll: %v", p)
	}

	a.poll(t, servicekey.RoleGateway, "gw-1", 812)
	a.poll(t, servicekey.RoleSession, "s-1", 811)
	if err := seenA.Flush(ctx, a.now); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	_, p = b.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	rows := enforcerRows(t, p)
	if p["applied"] != false || p["applied_reason"] != "enforcers_behind" || len(rows) != 2 ||
		rows["session/s-1"]["held_revision"] != float64(811) || rows["gateway/gw-1"]["last_seen"] != "2026-10-21T08:00:00Z" {
		t.Fatalf("after A's polls: %v", p)
	}

	// The session enforcer catches up, through A again; B reports it applied.
	a.now, b.now = a.now.Add(5*time.Second), b.now.Add(5*time.Second)
	a.poll(t, servicekey.RoleSession, "s-1", 812)
	if err := seenA.Flush(ctx, a.now); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	_, p = b.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if p["applied"] != true || p["applied_reason"] != "applied" || len(enforcerRows(t, p)) != 2 {
		t.Fatalf("after the catch-up: %v", p)
	}

	// The same staleness as one copy had: past FreshWindow the entries stop counting,
	// so B reports none fresh, and past Retention they are no longer listed.
	b.now = b.now.Add(enforcers.FreshWindow + time.Second)
	_, p = b.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if p["applied"] != false || p["applied_reason"] != "no_enforcers_seen" || len(enforcerRows(t, p)) != 2 {
		t.Fatalf("past the fresh window: %v", p)
	}
	b.now = a.now.Add(enforcers.Retention + time.Second)
	_, p = b.call(t, http.MethodGet, api.StatusPath, "", servicekey.RoleViewer)
	if len(p["enforcers"].([]any)) != 0 {
		t.Fatalf("past retention: %v", p)
	}
}
