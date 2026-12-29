package store_test

import (
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// design/21 §5.7: erasing an account that signs in with a device, Steam and
// Google removes all three bindings in the one transaction, leaves exactly one tombstone
// (the account's, never one per identity), and frees each identity: the same device signs
// in to a new account, and the same Steam and Google identities link to another account.
func TestEraseAccountRemovesEveryLinkedIdentity(t *testing.T) {
	db, ctx := testDB(t)
	device := "hmac2:" + deviceExternalID(t)
	login, err := db.Login(ctx, loginInput(t, device, "req-"+deviceExternalID(t)))
	if err != nil {
		t.Fatal(err)
	}
	account := login.AccountID
	steamID, googleSub := newSteamID(t), "google-"+deviceExternalID(t)
	if got := link(t, db, account, "steam", steamID); got != store.LinkAdded {
		t.Fatalf("link steam = %v", got)
	}
	if got := link(t, db, account, "google", googleSub); got != store.LinkAdded {
		t.Fatalf("link google = %v", got)
	}
	newFamily(t, db, account, time.Now().Add(time.Hour))
	if n := bindingsOf(t, db, account); n != 3 {
		t.Fatalf("the account has %d bindings before erasure, want 3", n)
	}

	tombstone := tokenHash(t)
	req := "req-" + deviceExternalID(t)
	erased, err := db.EraseAccount(ctx, account, tombstone, store.LoginEvent{RequestID: req})
	if err != nil || !erased {
		t.Fatalf("EraseAccount = %v, %v", erased, err)
	}
	for method, ext := range map[string]string{"device": device, "steam": steamID, "google": googleSub} {
		if n := countWhere(t, db, `SELECT count(*) FROM identity_binding WHERE method = $1 AND external_id = $2`, method, ext); n != 0 {
			t.Errorf("the %s binding survived the erasure", method)
		}
	}
	for what, n := range map[string]int{
		"account":          countWhere(t, db, `SELECT count(*) FROM account WHERE account_id = $1`, account),
		"identity_binding": bindingsOf(t, db, account),
		"refresh_token":    countWhere(t, db, `SELECT count(*) FROM refresh_token WHERE account_id = $1`, account),
	} {
		if n != 0 {
			t.Errorf("%d %s rows left for the erased account", n, what)
		}
	}
	if n := countWhere(t, db, `SELECT count(*) FROM erased_account WHERE account_hash = $1`, tombstone); n != 1 {
		t.Errorf("%d tombstones for the account, want exactly 1", n)
	}
	events := eventsFor(t, db, req)
	if len(events) != 1 || events[0].method != store.MethodErase || events[0].outcome != store.EventOK {
		t.Errorf("erasure events = %+v, want one ok erase event", events)
	}

	// R29: each identity is free again, and nothing leads back to the erased account.
	again, err := db.Login(ctx, loginInput(t, device, "req-"+deviceExternalID(t)))
	if err != nil {
		t.Fatal(err)
	}
	if !again.Created || again.AccountID == account {
		t.Errorf("the device after erasure = %+v, want a new account", again)
	}
	other := deviceAccount(t, db)
	if got := link(t, db, other, "steam", steamID); got != store.LinkAdded {
		t.Errorf("linking the erased account's Steam identity elsewhere = %v, want LinkAdded", got)
	}
	if got := link(t, db, other, "google", googleSub); got != store.LinkAdded {
		t.Errorf("linking the erased account's Google identity elsewhere = %v, want LinkAdded", got)
	}
}
