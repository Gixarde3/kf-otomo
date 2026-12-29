package store_test

import (
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ai_egress/internal/store"
	"github.com/otomo-live/otomo/services/ai_egress/internal/testdb"
)

// TestRetentionSweepsOldUsageAndSkipsUnderAnotherCopysLock: rows older than the period go, newer
// ones stay, and a copy that cannot take the lock sweeps nothing.
func TestRetentionSweepsOldUsageAndSkipsUnderAnotherCopysLock(t *testing.T) {
	db, ctx := testdb.Open(t)
	now := time.Now()
	old := now.Add(-100 * 24 * time.Hour)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO ai_usage (at, feature, owner, caller, outcome) VALUES ($1, 'localization_draft', 'team', 'staff-1', 'ok')`, old); err != nil {
		t.Fatal(err)
	}
	if err := db.Record(ctx, store.Usage{Feature: "localization_draft", Owner: "team", Caller: "staff-2", Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO ai_budget_daily (day, scope, key, requests) VALUES ($1::date, 'staff', 'staff-1', 1)`, old); err != nil {
		t.Fatal(err)
	}

	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, store.RetentionLockKey); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := db.SweepRetention(ctx, 90*24*time.Hour, now); err != nil || ran {
		t.Fatalf("under another copy's lock: ran %v, %v", ran, err)
	}
	_ = tx.Rollback(ctx)

	removed, ran, err := db.SweepRetention(ctx, 90*24*time.Hour, now)
	if err != nil || !ran || removed["ai_usage"] != 1 || removed["ai_budget_daily"] != 1 {
		t.Fatalf("sweep = %v, ran %v, %v", removed, ran, err)
	}
	var n int
	_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM ai_usage WHERE caller = 'staff-2'`).Scan(&n)
	if n != 1 {
		t.Errorf("the recent row is gone")
	}
	if removed, _, _ := db.SweepRetention(ctx, 0, now); len(removed) != 0 {
		t.Errorf("a zero period removed %v", removed)
	}
}
