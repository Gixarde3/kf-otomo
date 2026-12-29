package store_test

import (
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// TestRetentionSweepsAgedRowsAndHonoursTheWindowFloor: old replay records go, a budget row a
// configured window still counts stays even when the retention asks for less, and a second copy
// holding the lock makes the sweep skip.
func TestRetentionSweepsAgedRowsAndHonoursTheWindowFloor(t *testing.T) {
	f := newRich(t)
	p := uuid.New()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.db.Pool.Exec(f.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO idempotency (player_id, key, op, created_at) VALUES ($1, 'old', 'grant', now() - interval '400 days'), ($1, 'new', 'grant', now())`, p.String())
	exec(`INSERT INTO ledger_budget (id, player_id, currency, faucet, amount, granted_at) VALUES
		($2, $1, 'coin', 'x', 1, now() - interval '2 hours'), ($3, $1, 'coin', 'x', 1, now() - interval '30 hours')`,
		p.String(), uuid.New().String(), uuid.New().String())

	// Another copy holds the lock: this one skips and deletes nothing.
	conn, err := f.db.Pool.Acquire(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(f.ctx, `SELECT pg_advisory_lock($1)`, store.RetentionLockKey); err != nil {
		t.Fatal(err)
	}
	policy := store.RetentionPolicy{Idempotency: 8760 * time.Hour, Budgets: time.Hour, BudgetFloor: f.set.LongestBudgetWindow()}
	if _, ran, err := f.db.SweepRetention(f.ctx, policy); err != nil || ran {
		t.Fatalf("sweep while another copy holds the lock: ran=%v err=%v", ran, err)
	}
	if _, err := conn.Exec(f.ctx, `SELECT pg_advisory_unlock($1)`, store.RetentionLockKey); err != nil {
		t.Fatal(err)
	}
	conn.Release()

	deleted, ran, err := f.db.SweepRetention(f.ctx, policy)
	if err != nil || !ran {
		t.Fatalf("sweep: ran=%v err=%v", ran, err)
	}
	if deleted["idempotency"] != 1 || deleted["ledger_budget"] != 1 {
		t.Fatalf("deleted = %v, want one idempotency and one budget row (the 24h ceiling keeps the 2h one)", deleted)
	}
	if n := countWhere(t, f, `SELECT count(*) FROM idempotency WHERE player_id = $1::uuid`, p.String()); n != 1 {
		t.Errorf("idempotency rows left = %d, want 1", n)
	}
	if n := countWhere(t, f, `SELECT count(*) FROM ledger_budget WHERE player_id = $1::uuid`, p.String()); n != 1 {
		t.Errorf("budget rows left = %d, want 1", n)
	}
}
