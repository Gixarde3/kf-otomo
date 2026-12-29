package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// reapInput is the spec's defaults (01-auth §9).
func reapInput(now time.Time) store.ReapInput {
	return store.ReapInput{
		Now:                 now,
		RefreshRetention:    168 * time.Hour,
		LoginEventRetention: 2160 * time.Hour,
		Grace:               30 * time.Second,
	}
}

// insertToken writes one refresh_token row with explicit times and returns its hash.
func insertToken(t *testing.T, db *store.DB, account, family string, created time.Time, revoked bool, rotated *time.Time, expires time.Time) []byte {
	t.Helper()
	hash := tokenHash(t)
	if _, err := db.Pool.Exec(context.Background(),
		`INSERT INTO refresh_token (token_id, account_id, family_id, token_hash, revoked, rotated_at, expires_at, created_at)
		 VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7)`,
		account, family, hash, revoked, rotated, expires, created); err != nil {
		t.Fatal(err)
	}
	return hash
}

func tokenExists(t *testing.T, db *store.DB, hash []byte) bool {
	t.Helper()
	return countWhere(t, db, `SELECT count(*) FROM refresh_token WHERE token_hash = $1`, hash) == 1
}

// R30, R31 and 01-auth §13 item 15: one sweep deletes refresh rows revoked or expired for
// longer than the retention, budget windows older than 2 hours and audit rows older than
// their retention, and keeps everything else. A spent row rotated 5 s ago survives, and
// reuse detection on it still works afterwards.
func TestTheReaperDeletesOldRowsAndKeepsASpentRowInsideTheGraceWindow(t *testing.T) {
	db, ctx := testDB(t)
	account := newAccount(t, db)
	now := time.Now()
	family := func() string { f, _ := newFamily(t, db, account, now.Add(time.Hour)); return f }
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }

	// The spent row of a live family, rotated 5 s ago, and that family's successor.
	liveFamily := family()
	spentRecently := insertToken(t, db, account, liveFamily, now.Add(-time.Hour), true, at(-5*time.Second), now.Add(time.Hour))
	successor := insertToken(t, db, account, liveFamily, now.Add(-5*time.Second), false, nil, now.Add(720*time.Hour))
	// Revoked by logout 8 days ago (created then; there is no revoked_at column).
	revokedLongAgo := insertToken(t, db, account, family(), now.Add(-8*24*time.Hour), true, nil, now.Add(22*24*time.Hour))
	// Spent 8 days ago.
	spentLongAgo := insertToken(t, db, account, family(), now.Add(-9*24*time.Hour), true, at(-8*24*time.Hour), now.Add(21*24*time.Hour))
	// Expired 8 days ago, never revoked.
	expiredLongAgo := insertToken(t, db, account, family(), now.Add(-38*24*time.Hour), false, nil, now.Add(-8*24*time.Hour))
	// Expired yesterday: inside the retention, kept.
	expiredRecently := insertToken(t, db, account, family(), now.Add(-31*24*time.Hour), false, nil, now.Add(-24*time.Hour))

	oldWindow, newWindow := tokenHash(t), tokenHash(t)
	for key, start := range map[string]time.Time{string(oldWindow): now.Add(-3 * time.Hour), string(newWindow): now.Truncate(time.Hour)} {
		if _, err := db.Pool.Exec(ctx,
			`INSERT INTO create_budget (window_start, key_kind, key_hash, count) VALUES ($1, 'ip', $2, 1)`,
			start, []byte(key)); err != nil {
			t.Fatal(err)
		}
	}
	oldEvent, newEvent := "req-"+deviceExternalID(t), "req-"+deviceExternalID(t)
	for req, created := range map[string]time.Time{oldEvent: now.Add(-91 * 24 * time.Hour), newEvent: now.Add(-24 * time.Hour)} {
		if _, err := db.Pool.Exec(ctx,
			`INSERT INTO auth_login_event (method, outcome, request_id, created_at) VALUES ('device', 'ok', $1, $2)`,
			req, created); err != nil {
			t.Fatal(err)
		}
	}

	res, err := db.Reap(ctx, reapInput(now))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.RefreshTokens < 3 || res.Budgets < 1 || res.Events < 1 {
		t.Errorf("sweep = %+v, want it to run and delete at least 3, 1 and 1", res)
	}
	for name, tc := range map[string]struct {
		hash []byte
		kept bool
	}{
		"spent 5 s ago":      {spentRecently, true},
		"its successor":      {successor, true},
		"expired yesterday":  {expiredRecently, true},
		"revoked 8 days ago": {revokedLongAgo, false},
		"spent 8 days ago":   {spentLongAgo, false},
		"expired 8 days ago": {expiredLongAgo, false},
	} {
		if got := tokenExists(t, db, tc.hash); got != tc.kept {
			t.Errorf("%s: present = %v, want %v", name, got, tc.kept)
		}
	}
	if n := countWhere(t, db, `SELECT count(*) FROM create_budget WHERE key_hash = $1`, oldWindow); n != 0 {
		t.Error("a budget window 3 hours old survived")
	}
	if n := countWhere(t, db, `SELECT count(*) FROM create_budget WHERE key_hash = $1`, newWindow); n != 1 {
		t.Error("the current budget window was deleted")
	}
	if len(eventsFor(t, db, oldEvent)) != 0 || len(eventsFor(t, db, newEvent)) != 1 {
		t.Error("the audit retention deleted the wrong rows")
	}

	// R17: the evidence is still there, so the spent token is still recognised: inside
	// the window it is raced, after it the family is revoked.
	if res := rotateAt(t, db, spentRecently, tokenHash(t), now, 30*time.Second); res.Outcome != store.RotateRaced {
		t.Errorf("the kept spent row inside grace = %+v, want raced", res)
	}
	if res := rotateAt(t, db, spentRecently, tokenHash(t), now.Add(time.Minute), 30*time.Second); res.Outcome != store.RotateReused {
		t.Errorf("the kept spent row after grace = %+v, want reuse", res)
	}
}

// R31 against a misconfiguration: even with a retention shorter than the grace window,
// a row rotated inside the window is kept.
func TestTheReaperNeverDeletesARowRotatedInsideTheGraceWindow(t *testing.T) {
	db, _ := testDB(t)
	account := newAccount(t, db)
	now := time.Now()
	f, _ := newFamily(t, db, account, now.Add(time.Hour))
	rotated := now.Add(-10 * time.Second)
	spent := insertToken(t, db, account, f, now.Add(-time.Minute), true, &rotated, now.Add(time.Hour))

	in := reapInput(now)
	in.RefreshRetention = time.Second
	in.Grace = time.Minute
	if _, err := db.Reap(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if !tokenExists(t, db, spent) {
		t.Error("a row rotated 10 s ago was deleted inside a 1 min grace window")
	}
}

// R30: the sweep runs under an advisory lock, so while another replica holds it this
// one skips and deletes nothing.
func TestASecondReaperSkipsWhileTheFirstHoldsTheLock(t *testing.T) {
	db, ctx := testDB(t)
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, store.ReaperLockKey); err != nil {
		t.Fatal(err)
	}
	res, err := db.Reap(ctx, reapInput(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if res.Ran {
		t.Errorf("a sweep ran while another held the lock: %+v", res)
	}
}

// design/41: a zero retention keeps the table, and a backlog larger than one batch is
// deleted in full, batch by batch, in one sweep.
func TestTheReaperKeepsAZeroRetentionAndDeletesABacklogInBatches(t *testing.T) {
	db, ctx := testDB(t)
	now := time.Now()
	tag := "req-backlog-" + deviceExternalID(t)
	if _, err := db.Pool.Exec(ctx,
		`INSERT INTO auth_login_event (method, outcome, request_id, created_at)
		 SELECT 'device', 'ok', $1, $2 FROM generate_series(1, $3)`,
		tag, now.Add(-100*24*time.Hour), store.ReapBatch+7); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		return countWhere(t, db, `SELECT count(*) FROM auth_login_event WHERE request_id = $1`, tag)
	}

	keep := reapInput(now)
	keep.LoginEventRetention = 0
	if res, err := db.Reap(ctx, keep); err != nil || !res.Ran {
		t.Fatalf("sweep = %+v, %v", res, err)
	}
	if n := count(); n != store.ReapBatch+7 {
		t.Fatalf("a zero retention deleted events: %d left", n)
	}

	res, err := db.Reap(ctx, reapInput(now))
	if err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 || res.Events < int64(store.ReapBatch+7) {
		t.Errorf("after the sweep %d left, %d reported, want 0 and at least %d", n, res.Events, store.ReapBatch+7)
	}
}
