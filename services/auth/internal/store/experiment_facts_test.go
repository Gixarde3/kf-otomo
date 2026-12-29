package store_test

import (
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// TestCountSignInsCountsOnlySignInsInsideEachWindow: ok sign-ins count; a refused one, a link,
// an unlink and another account's do not; the window is [from, to).
func TestCountSignInsCountsOnlySignInsInsideEachWindow(t *testing.T) {
	db, ctx := testDB(t)
	a, b := newAccount(t, db), newAccount(t, db)
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	insert := func(account, method, outcome string, at time.Time) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx,
			`INSERT INTO auth_login_event (account_id, method, outcome, request_id, created_at) VALUES ($1, $2, $3, $4, $5)`,
			account, method, outcome, "req-"+uuid.NewV7().String(), at); err != nil {
			t.Fatal(err)
		}
	}
	insert(a, "device", "ok", base)
	insert(a, "device", "ok", base.Add(26*time.Hour))
	insert(a, "steam", "ok", base.Add(30*time.Hour))
	insert(a, "device", "invalid", base.Add(31*time.Hour))
	insert(a, "link:steam", "ok", base.Add(32*time.Hour))
	insert(a, "unlink:steam", "ok", base.Add(33*time.Hour))
	insert(a, "device", "ok", base.Add(48*time.Hour)) // at the window's end: outside
	insert(b, "device", "ok", base.Add(30*time.Hour))

	got, err := db.CountSignIns(ctx, []store.LoginWindow{
		{AccountID: a, From: base.Add(24 * time.Hour), To: base.Add(48 * time.Hour)},
		{AccountID: a, From: base, To: base.Add(7 * 24 * time.Hour)},
		{AccountID: b, From: base.Add(24 * time.Hour), To: base.Add(48 * time.Hour)},
		{AccountID: uuid.NewV7().String(), From: base, To: base.Add(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{2, 4, 1, 0}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("window %d: %d sign-ins, want %d (all %v)", i, got[i], want[i], got)
		}
	}
	if empty, err := db.CountSignIns(ctx, nil); err != nil || len(empty) != 0 {
		t.Errorf("no windows: %v, %v", empty, err)
	}
}
