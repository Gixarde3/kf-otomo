package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

func countWhere(t *testing.T, db *store.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// R28: erasure runs in one transaction and leaves nothing of the account but its
// tombstone (an HMAC, never the id) and one ok audit row. Another account is untouched,
// and a second erasure finds nothing to do and writes nothing.
func TestEraseAccountRemovesEveryRowAndLeavesOneTombstone(t *testing.T) {
	db, ctx := testDB(t)
	ext := "hmac2:" + deviceExternalID(t)
	login, err := db.Login(ctx, loginInput(t, ext, "req-"+deviceExternalID(t)))
	if err != nil {
		t.Fatal(err)
	}
	account := login.AccountID
	newFamily(t, db, account, time.Now().Add(time.Hour))
	survivor := newAccount(t, db)
	newFamily(t, db, survivor, time.Now().Add(time.Hour))

	hash := tokenHash(t) // random: the test database keeps every run's rows
	req := "req-" + deviceExternalID(t)
	erased, err := db.EraseAccount(ctx, account, hash, store.LoginEvent{RequestID: req})
	if err != nil {
		t.Fatal(err)
	}
	if !erased {
		t.Fatal("EraseAccount reported nothing erased")
	}
	for what, n := range map[string]int{
		"account":          countWhere(t, db, `SELECT count(*) FROM account WHERE account_id = $1`, account),
		"identity_binding": countWhere(t, db, `SELECT count(*) FROM identity_binding WHERE account_id = $1`, account),
		"refresh_token":    countWhere(t, db, `SELECT count(*) FROM refresh_token WHERE account_id = $1`, account),
	} {
		if n != 0 {
			t.Errorf("%d %s rows left for the erased account", n, what)
		}
	}
	if n := countWhere(t, db, `SELECT count(*) FROM erased_account WHERE account_hash = $1`, hash); n != 1 {
		t.Errorf("%d tombstones, want 1", n)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM erased_account WHERE account_hash = $1::text::bytea`, account); n != 0 {
		t.Error("a tombstone holds the raw account id")
	}
	events := eventsFor(t, db, req)
	if len(events) != 1 || events[0].outcome != store.EventOK || events[0].accountID == nil || *events[0].accountID != account ||
		events[0].method != store.MethodErase {
		t.Errorf("erasure events = %+v, want one ok %s event for %s", events, store.MethodErase, account)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM refresh_token WHERE account_id = $1 AND NOT revoked`, survivor); n != 1 {
		t.Errorf("another account's family was touched: %d live rows", n)
	}

	again, err := db.EraseAccount(ctx, account, hash, store.LoginEvent{RequestID: req})
	if err != nil || again {
		t.Errorf("a second erasure = %v, %v; want nothing erased and no error", again, err)
	}
	if n := len(eventsFor(t, db, req)); n != 1 {
		t.Errorf("a second erasure wrote an event: %d now", n)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM erased_account WHERE account_hash = $1`, hash); n != 1 {
		t.Errorf("%d tombstones after a second erasure, want 1", n)
	}
}

// R29: after erasure the same binding is new: a login creates a new account with a new
// sub and no link to the old one.
func TestALoginAfterErasureCreatesANewAccount(t *testing.T) {
	db, ctx := testDB(t)
	ext := "hmac2:" + deviceExternalID(t)
	first, err := db.Login(ctx, loginInput(t, ext, "req-"+deviceExternalID(t)))
	if err != nil {
		t.Fatal(err)
	}
	hash := tokenHash(t)
	if _, err := db.EraseAccount(ctx, first.AccountID, hash, store.LoginEvent{}); err != nil {
		t.Fatal(err)
	}
	again, err := db.Login(ctx, loginInput(t, ext, "req-"+deviceExternalID(t)))
	if err != nil {
		t.Fatal(err)
	}
	if !again.Created || again.AccountID == first.AccountID {
		t.Errorf("login after erasure = %+v, want a new account, not %s", again, first.AccountID)
	}
}
