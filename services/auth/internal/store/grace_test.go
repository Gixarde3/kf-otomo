package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// rotateAt is rotate with an explicit clock and grace window.
func rotateAt(t *testing.T, db *store.DB, from, to []byte, now time.Time, grace time.Duration) store.RotateResult {
	t.Helper()
	res, err := db.RotateRefreshToken(context.Background(), store.RotateInput{
		TokenHash: from, NewTokenHash: to, TTL: 720 * time.Hour, Now: now, Grace: grace,
	})
	if err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}
	return res
}

// familyRows is a snapshot of every row in a family, for proving a call wrote nothing.
type familyRow struct {
	hash      string
	revoked   bool
	rotatedAt *time.Time
	expiresAt time.Time
}

func familyRows(t *testing.T, db *store.DB, family string) []familyRow {
	t.Helper()
	rows, err := db.Pool.Query(context.Background(),
		`SELECT encode(token_hash, 'hex'), revoked, rotated_at, expires_at
		 FROM refresh_token WHERE family_id = $1 ORDER BY created_at, token_hash`, family)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []familyRow
	for rows.Next() {
		var r familyRow
		if err := rows.Scan(&r.hash, &r.revoked, &r.rotatedAt, &r.expiresAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func sameRows(a, b []familyRow) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.hash != y.hash || x.revoked != y.revoked || !x.expiresAt.Equal(y.expiresAt) ||
			(x.rotatedAt == nil) != (y.rotatedAt == nil) || (x.rotatedAt != nil && !x.rotatedAt.Equal(*y.rotatedAt)) {
			return false
		}
	}
	return true
}

// R14: a spent token presented inside the grace window is refused as raced, nothing is
// written, the family stays live, and the first caller's successor still rotates.
func TestASpentTokenInsideTheGraceWindowIsRacedAndWritesNothing(t *testing.T) {
	db, _ := testDB(t)
	account := newAccount(t, db)
	first, second, third := tokenHash(t), tokenHash(t), tokenHash(t)
	family, err := db.InsertRefreshToken(context.Background(), account, first, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if res := rotateAt(t, db, first, second, t0, 30*time.Second); res.Outcome != store.RotateRotated {
		t.Fatalf("first rotation = %+v", res)
	}
	before := familyRows(t, db, family)

	res := rotateAt(t, db, first, tokenHash(t), t0.Add(time.Second), 30*time.Second)
	if res.Outcome != store.RotateRaced {
		t.Fatalf("spent token 1 s later = %+v, want raced", res)
	}
	if res.FamilyID != family || res.AccountID != account {
		t.Errorf("raced result names %s/%s, want %s/%s", res.AccountID, res.FamilyID, account, family)
	}
	if after := familyRows(t, db, family); !sameRows(before, after) {
		t.Errorf("a raced presentation changed the family:\nbefore %+v\nafter  %+v", before, after)
	}
	if res := rotateAt(t, db, second, third, t0.Add(2*time.Second), 30*time.Second); res.Outcome != store.RotateRotated {
		t.Errorf("the successor after a race = %+v, want rotated", res)
	}
}

// R15: after the window the same presentation is reuse, and the whole family dies.
func TestASpentTokenAfterTheGraceWindowRevokesTheFamily(t *testing.T) {
	db, _ := testDB(t)
	account := newAccount(t, db)
	first, second := tokenHash(t), tokenHash(t)
	family, err := db.InsertRefreshToken(context.Background(), account, first, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	rotateAt(t, db, first, second, t0, 30*time.Second)

	// Exactly at the boundary is already outside: the window is [rotated_at, rotated_at+grace).
	if res := rotateAt(t, db, first, tokenHash(t), t0.Add(30*time.Second), 30*time.Second); res.Outcome != store.RotateReused {
		t.Fatalf("spent token at the end of the window = %+v, want reuse", res)
	}
	for _, r := range familyRows(t, db, family) {
		if !r.revoked {
			t.Errorf("row %s is still live after reuse", r.hash)
		}
	}
	// The successor was revoked by the family revocation, not spent, so it is revoked.
	if res := rotateAt(t, db, second, tokenHash(t), t0.Add(31*time.Second), 30*time.Second); res.Outcome != store.RotateRevoked {
		t.Errorf("the successor after reuse = %+v, want revoked", res)
	}
}

// R15: a zero grace restores the behaviour before the window existed exactly.
func TestAZeroGraceRevokesTheFamilyOnTheFirstReuse(t *testing.T) {
	db, _ := testDB(t)
	account := newAccount(t, db)
	first, second := tokenHash(t), tokenHash(t)
	family, err := db.InsertRefreshToken(context.Background(), account, first, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	rotateAt(t, db, first, second, t0, 0)
	if res := rotateAt(t, db, first, tokenHash(t), t0.Add(time.Millisecond), 0); res.Outcome != store.RotateReused {
		t.Fatalf("spent token with no grace = %+v, want reuse", res)
	}
	for _, r := range familyRows(t, db, family) {
		if !r.revoked {
			t.Errorf("row %s is still live after reuse with no grace", r.hash)
		}
	}
}

// R16: grace is for a token a rotation spent. One revoked by logout, a session revoke or
// an erasure has no rotated_at, and gets the family revocation at once.
func TestARevokedTokenGetsNoGrace(t *testing.T) {
	db, ctx := testDB(t)
	account := newAccount(t, db)
	tok := tokenHash(t)
	if _, err := db.InsertRefreshToken(ctx, account, tok, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := db.RevokeRefreshFamily(ctx, tok); err != nil {
		t.Fatal(err)
	}
	if res := rotateAt(t, db, tok, tokenHash(t), time.Now(), 5*time.Minute); res.Outcome != store.RotateRevoked {
		t.Errorf("a logged-out token inside the window = %+v, want revoked", res)
	}
}

// R18: two clients refresh with one token at the same moment. Exactly one rotates, the
// other is raced, and the family stays live: the winner's successor still works.
func TestTwoConcurrentRefreshesOfOneTokenLeaveOneWinnerAndALiveFamily(t *testing.T) {
	db, ctx := testDB(t)
	account := newAccount(t, db)
	tok := tokenHash(t)
	family, err := db.InsertRefreshToken(ctx, account, tok, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	var (
		wg         sync.WaitGroup
		start      = make(chan struct{})
		results    [2]store.RotateResult
		errs       [2]error
		successors = [2][]byte{tokenHash(t), tokenHash(t)}
	)
	for i := range 2 {
		wg.Go(func() {
			<-start
			results[i], errs[i] = db.RotateRefreshToken(ctx, store.RotateInput{
				TokenHash: tok, NewTokenHash: successors[i], TTL: time.Hour, Now: time.Now(), Grace: 30 * time.Second,
			})
		})
	}
	close(start)
	wg.Wait()

	winner := -1
	raced := 0
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("refresh %d: %v", i, errs[i])
		}
		switch results[i].Outcome {
		case store.RotateRotated:
			if winner >= 0 {
				t.Fatal("both refreshes rotated the same token")
			}
			winner = i
		case store.RotateRaced:
			raced++
		default:
			t.Errorf("refresh %d = %+v, want rotated or raced", i, results[i])
		}
	}
	if winner < 0 || raced != 1 {
		t.Fatalf("winner=%d raced=%d, want one of each", winner, raced)
	}
	var live int
	if err := db.Pool.QueryRow(ctx,
		`SELECT count(*) FROM refresh_token WHERE family_id = $1 AND NOT revoked`, family).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 1 {
		t.Errorf("%d live rows in the family, want the winner's successor only", live)
	}
	if res := rotateAt(t, db, successors[winner], tokenHash(t), time.Now(), 30*time.Second); res.Outcome != store.RotateRotated {
		t.Errorf("the winner's successor = %+v, want rotated", res)
	}
}
