package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// newFamily starts a family for account with its first token expiring at expires.
func newFamily(t *testing.T, db *store.DB, account string, expires time.Time) (family string, first []byte) {
	t.Helper()
	first = tokenHash(t)
	family, err := db.InsertRefreshToken(context.Background(), account, first, expires)
	if err != nil {
		t.Fatal(err)
	}
	return family, first
}

// R20 and G4: the list holds the account's live families only (at least one row neither
// revoked nor expired), newest first. last_used_at is the latest rotation, or the login
// when there has been none; expires_at is the live row's.
func TestListSessionsShowsOnlyLiveFamiliesNewestFirst(t *testing.T) {
	db, ctx := testDB(t)
	account, other := newAccount(t, db), newAccount(t, db)
	now := time.Now()

	older, olderTok := newFamily(t, db, account, now.Add(time.Hour))
	time.Sleep(10 * time.Millisecond)
	newer, _ := newFamily(t, db, account, now.Add(2*time.Hour))
	revoked, revokedTok := newFamily(t, db, account, now.Add(time.Hour))
	if err := db.RevokeRefreshFamily(ctx, revokedTok); err != nil {
		t.Fatal(err)
	}
	expired, _ := newFamily(t, db, account, now.Add(-time.Minute))
	newFamily(t, db, other, now.Add(time.Hour))

	rotatedAt := now.Add(time.Second)
	successor := tokenHash(t)
	if res := rotateAt(t, db, olderTok, successor, rotatedAt, 30*time.Second); res.Outcome != store.RotateRotated {
		t.Fatal(res)
	}

	got, err := db.ListSessions(ctx, account, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].FamilyID != newer || got[1].FamilyID != older {
		t.Fatalf("sessions = %+v, want [%s, %s] (not %s revoked, not %s expired)", got, newer, older, revoked, expired)
	}
	o := got[1]
	if !o.LastUsedAt.Truncate(time.Millisecond).Equal(rotatedAt.Truncate(time.Millisecond)) {
		t.Errorf("last_used_at = %v, want the rotation at %v", o.LastUsedAt, rotatedAt)
	}
	if !o.ExpiresAt.After(rotatedAt.Add(700 * time.Hour)) {
		t.Errorf("expires_at = %v, want the successor's sliding expiry", o.ExpiresAt)
	}
	if n := got[0]; !n.LastUsedAt.Equal(n.CreatedAt) {
		t.Errorf("a family never refreshed has last_used_at %v, want its created_at %v", n.LastUsedAt, n.CreatedAt)
	}
}

// R21: revoking a family ends it for its own account only; another account's family of
// the same id is untouched, and so are this account's other families.
func TestRevokeSessionEndsOnlyThatFamilyOfThatAccount(t *testing.T) {
	db, ctx := testDB(t)
	account, other := newAccount(t, db), newAccount(t, db)
	mine, mineTok := newFamily(t, db, account, time.Now().Add(time.Hour))
	keep, _ := newFamily(t, db, account, time.Now().Add(time.Hour))
	theirs, _ := newFamily(t, db, other, time.Now().Add(time.Hour))

	if err := db.RevokeSession(ctx, other, mine); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.ListSessions(ctx, account, time.Now()); len(got) != 2 {
		t.Fatalf("another account revoked my family: %d sessions left", len(got))
	}
	if err := db.RevokeSession(ctx, account, mine); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListSessions(ctx, account, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].FamilyID != keep {
		t.Errorf("after revoking %s: %+v, want only %s", mine, got, keep)
	}
	if got, _ := db.ListSessions(ctx, other, time.Now()); len(got) != 1 || got[0].FamilyID != theirs {
		t.Errorf("the other account's sessions changed: %+v", got)
	}
	// R16: a revoked row was never spent, so it gets no grace and its refresh revokes.
	if res := rotateAt(t, db, mineTok, tokenHash(t), time.Now(), 5*time.Minute); res.Outcome != store.RotateRevoked {
		t.Errorf("refresh of a revoked session = %+v, want revoked", res)
	}
}

// R22: revoking every session ends every family of the account and nothing else.
func TestRevokeAllSessionsEndsEveryFamilyOfTheAccount(t *testing.T) {
	db, ctx := testDB(t)
	account, other := newAccount(t, db), newAccount(t, db)
	newFamily(t, db, account, time.Now().Add(time.Hour))
	newFamily(t, db, account, time.Now().Add(time.Hour))
	newFamily(t, db, other, time.Now().Add(time.Hour))

	if err := db.RevokeAllSessions(ctx, account); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.ListSessions(ctx, account, time.Now()); len(got) != 0 {
		t.Errorf("%d sessions left after revoking all", len(got))
	}
	if got, _ := db.ListSessions(ctx, other, time.Now()); len(got) != 1 {
		t.Errorf("another account lost sessions: %d left", len(got))
	}
}
