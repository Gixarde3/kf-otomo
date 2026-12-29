package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

func newSteamID(t *testing.T) string {
	t.Helper()
	const digits = "0123456789"
	raw := tokenHash(t)
	id := []byte("7656119")
	for _, b := range raw[:10] {
		id = append(id, digits[int(b)%10])
	}
	return string(id)
}

func link(t *testing.T, db *store.DB, account, method, ext string) store.LinkOutcome {
	t.Helper()
	out, err := db.LinkIdentity(context.Background(), store.LinkInput{
		AccountID: account, Method: method, ExternalID: ext, DisplayHint: ext,
		Event: store.LoginEvent{RequestID: "req-" + deviceExternalID(t)},
	})
	if err != nil {
		t.Fatalf("link %s: %v", method, err)
	}
	return out
}

func unlink(t *testing.T, db *store.DB, account, method, keep string) store.UnlinkResult {
	t.Helper()
	res, err := db.UnlinkIdentity(context.Background(), store.UnlinkInput{
		AccountID: account, Method: method, KeepFamily: keep,
		Event: store.LoginEvent{RequestID: "req-" + deviceExternalID(t)},
	})
	if err != nil {
		t.Fatalf("unlink %s: %v", method, err)
	}
	return res
}

// deviceAccount is an account with one device binding, as a device login makes it.
func deviceAccount(t *testing.T, db *store.DB) string {
	t.Helper()
	id, _, err := db.FindOrCreateAccount(context.Background(), store.MethodDevice, "hmac2:"+deviceExternalID(t))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// design/21 §5.2 and §5.4: a link adds the identity with its display hint and an ok
// audit row, a repeat is a no-op, the same identity is refused for another account, a
// second identity of a linked method is refused, and a link to an erased account is
// refused. Only the two that commit write an event.
func TestLinkIdentityRules(t *testing.T) {
	db, ctx := testDB(t)
	a, b := deviceAccount(t, db), deviceAccount(t, db)
	steamID := newSteamID(t)

	if got := link(t, db, a, "steam", steamID); got != store.LinkAdded {
		t.Fatalf("first link = %v, want LinkAdded", got)
	}
	if got := link(t, db, a, "steam", steamID); got != store.LinkAlreadyLinked {
		t.Errorf("a repeat = %v, want LinkAlreadyLinked", got)
	}
	if got := link(t, db, b, "steam", steamID); got != store.LinkTaken {
		t.Errorf("the same identity for another account = %v, want LinkTaken", got)
	}
	if got := link(t, db, a, "steam", newSteamID(t)); got != store.LinkMethodTaken {
		t.Errorf("a second Steam identity = %v, want LinkMethodTaken", got)
	}
	if got := link(t, db, "00000000-0000-4000-8000-000000000000", "steam", newSteamID(t)); got != store.LinkNoAccount {
		t.Errorf("a link to no account = %v, want LinkNoAccount", got)
	}

	list, err := db.ListIdentities(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Method != "device" || list[1].Method != "steam" ||
		list[0].DisplayHint != nil || list[1].DisplayHint == nil || *list[1].DisplayHint != steamID {
		t.Errorf("identities of a = %+v", list)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM auth_login_event WHERE account_id = $1 AND method = 'link:steam' AND outcome = 'ok'`, a); n != 2 {
		t.Errorf("%d ok link events for a, want 2 (the add and the no-op)", n)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM auth_login_event WHERE account_id = $1`, b); n != 0 {
		t.Errorf("a refused link wrote %d events in the store; the handler records refusals", n)
	}
	if got := bindingsOf(t, db, b); got != 1 {
		t.Errorf("b has %d bindings after the refused link, want 1", got)
	}
}

// A single-use credential is recorded in the link's transaction: the second link with the
// same one is LinkReplayed, and a link that is refused for another reason leaves it
// unspent.
func TestLinkIdentityRecordsTheSingleUseCredential(t *testing.T) {
	db, ctx := testDB(t)
	a, b := deviceAccount(t, db), deviceAccount(t, db)
	taken := newSteamID(t)
	link(t, db, b, "steam", taken)

	use := func() *store.SingleUse {
		return &store.SingleUse{Method: "steam", Hash: tokenHash(t), ExpiresAt: time.Now().Add(time.Hour)}
	}
	refusedTicket := use()
	out, err := db.LinkIdentity(ctx, store.LinkInput{AccountID: a, Method: "steam", ExternalID: taken, SingleUse: refusedTicket})
	if err != nil || out != store.LinkTaken {
		t.Fatalf("link a taken identity = %v %v", out, err)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM provider_credential_seen WHERE credential_hash = $1`, refusedTicket.Hash); n != 0 {
		t.Error("a refused link spent its ticket")
	}

	ticket := use()
	in := store.LinkInput{AccountID: a, Method: "steam", ExternalID: newSteamID(t), SingleUse: ticket}
	if out, err := db.LinkIdentity(ctx, in); err != nil || out != store.LinkAdded {
		t.Fatalf("link = %v %v", out, err)
	}
	if out, err := db.LinkIdentity(ctx, in); err != nil || out != store.LinkReplayed {
		t.Errorf("the same ticket again = %v %v, want LinkReplayed", out, err)
	}
}

// design/21 §5.4, approved change 1: two links of two different Steam ids to one account
// at once serialise on the account row, and exactly one wins; the other is
// LinkMethodTaken. Run several times, because a race that is not there passes once.
func TestTwoConcurrentLinksOfDifferentSteamIDs(t *testing.T) {
	db, _ := testDB(t)
	for range 10 {
		account := deviceAccount(t, db)
		ids := []string{newSteamID(t), newSteamID(t)}
		outs := make([]store.LinkOutcome, 2)
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				outs[i] = link(t, db, account, "steam", ids[i])
			}()
		}
		wg.Wait()
		added, refused := 0, 0
		for _, o := range outs {
			switch o {
			case store.LinkAdded:
				added++
			case store.LinkMethodTaken:
				refused++
			}
		}
		if added != 1 || refused != 1 {
			t.Fatalf("outcomes %v, want one LinkAdded and one LinkMethodTaken", outs)
		}
		if n := countWhere(t, db, `SELECT count(*) FROM identity_binding WHERE account_id = $1 AND method = 'steam'`, account); n != 1 {
			t.Fatalf("%d Steam bindings, want 1", n)
		}
	}
}

// design/21 §5.2 and §5.5: unlinking a method removes it and revokes every other live
// family, keeping the caller's; unlinking a method not linked is a no-op; unlinking the
// last method is refused and changes nothing.
func TestUnlinkIdentityRules(t *testing.T) {
	db, ctx := testDB(t)
	account := deviceAccount(t, db)
	link(t, db, account, "steam", newSteamID(t))
	keep, _ := newFamily(t, db, account, time.Now().Add(time.Hour))
	other, _ := newFamily(t, db, account, time.Now().Add(time.Hour))

	if got := unlink(t, db, account, "google", keep); got.Outcome != store.UnlinkNotLinked {
		t.Errorf("unlink a method not linked = %+v, want UnlinkNotLinked", got)
	}
	res := unlink(t, db, account, "device", keep)
	if res.Outcome != store.UnlinkRemoved || res.RevokedFamilies != 1 {
		t.Errorf("unlink device = %+v, want UnlinkRemoved revoking 1 family", res)
	}
	live := func(family string) int {
		return countWhere(t, db, `SELECT count(*) FROM refresh_token WHERE family_id = $1 AND NOT revoked`, family)
	}
	if live(keep) != 1 || live(other) != 0 {
		t.Errorf("after the unlink: the caller's family has %d live rows, the other %d; want 1 and 0", live(keep), live(other))
	}
	if got := unlink(t, db, account, "steam", keep); got.Outcome != store.UnlinkLast {
		t.Errorf("unlink the last method = %+v, want UnlinkLast", got)
	}
	list, err := db.ListIdentities(ctx, account)
	if err != nil || len(list) != 1 || list[0].Method != "steam" {
		t.Errorf("identities = %+v %v, want only steam", list, err)
	}
	if got := unlink(t, db, "00000000-0000-4000-8000-000000000000", "steam", ""); got.Outcome != store.UnlinkNoAccount {
		t.Errorf("unlink on no account = %+v", got)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM auth_login_event WHERE account_id = $1 AND method LIKE 'unlink:%' AND outcome = 'ok'`, account); n != 1 {
		t.Errorf("%d ok unlink events, want 1 (the removal; the no-op writes none)", n)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM auth_login_event WHERE account_id = $1 AND method = 'unlink:google'`, account); n != 0 {
		t.Errorf("unlinking a method the account never had wrote %d audit rows", n)
	}
}

// design/21 §5.4, approved change 1: two unlinks of an account's last two methods at
// once serialise, and the account keeps exactly one. Run several times.
func TestTwoConcurrentUnlinksOfTheLastTwoMethods(t *testing.T) {
	db, ctx := testDB(t)
	for range 10 {
		account := deviceAccount(t, db)
		link(t, db, account, "steam", newSteamID(t))
		methods := []string{"device", "steam"}
		outs := make([]store.UnlinkOutcome, 2)
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				outs[i] = unlink(t, db, account, methods[i], "").Outcome
			}()
		}
		wg.Wait()
		removed, last := 0, 0
		for _, o := range outs {
			switch o {
			case store.UnlinkRemoved:
				removed++
			case store.UnlinkLast:
				last++
			}
		}
		if removed != 1 || last != 1 {
			t.Fatalf("outcomes %v, want one UnlinkRemoved and one UnlinkLast", outs)
		}
		if list, err := db.ListIdentities(ctx, account); err != nil || len(list) != 1 {
			t.Fatalf("the account has %d identities (%v), want 1", len(list), err)
		}
	}
}

// design/21 §5.4: a sign-in that creates a Steam identity and a link of the same identity
// to another account race on the binding's primary key, and exactly one owns it.
func TestASignInAndALinkOfOneIdentityRace(t *testing.T) {
	db, ctx := testDB(t)
	for range 10 {
		account := deviceAccount(t, db)
		steamID := newSteamID(t)
		var wg sync.WaitGroup
		var linkOut store.LinkOutcome
		var loginRes store.LoginResult
		var loginErr error
		wg.Add(2)
		go func() { defer wg.Done(); linkOut = link(t, db, account, "steam", steamID) }()
		go func() {
			defer wg.Done()
			loginRes, loginErr = db.Login(ctx, store.LoginInput{
				Method: "steam", ExternalID: steamID, RefreshHash: tokenHash(t), RefreshExpiresAt: time.Now().Add(time.Hour),
				Event: store.LoginEvent{RequestID: "req-" + deviceExternalID(t)},
			})
		}()
		wg.Wait()
		if loginErr != nil {
			t.Fatal(loginErr)
		}
		owner := countWhere(t, db, `SELECT count(*) FROM identity_binding WHERE method = 'steam' AND external_id = $1`, steamID)
		if owner != 1 {
			t.Fatalf("%d bindings for one Steam id, want 1", owner)
		}
		switch linkOut {
		case store.LinkAdded:
			if loginRes.AccountID != account || loginRes.Created {
				t.Fatalf("the link won but the sign-in landed on %s (created %v), want %s", loginRes.AccountID, loginRes.Created, account)
			}
		case store.LinkTaken:
			if !loginRes.Created {
				t.Fatal("the link lost but the sign-in did not create the account")
			}
		default:
			t.Fatalf("link = %v", linkOut)
		}
	}
}

// design/21 §3.1: a sign-in records its single-use credential in the login's
// transaction. The same credential again is Replayed and writes nothing: no account, no
// refresh family, no event. A sign-in creates its binding with the display hint.
func TestLoginRefusesAReplayedCredential(t *testing.T) {
	db, ctx := testDB(t)
	steamID := newSteamID(t)
	ticket := &store.SingleUse{Method: "steam", Hash: tokenHash(t), ExpiresAt: time.Now().Add(time.Hour)}
	in := func() store.LoginInput {
		return store.LoginInput{
			Method: "steam", ExternalID: steamID, DisplayHint: steamID, SingleUse: ticket,
			RefreshHash: tokenHash(t), RefreshExpiresAt: time.Now().Add(time.Hour),
			Event: store.LoginEvent{RequestID: "req-" + deviceExternalID(t)},
		}
	}
	first, err := db.Login(ctx, in())
	if err != nil || !first.Created || first.Replayed {
		t.Fatalf("first sign-in = %+v %v", first, err)
	}
	second, err := db.Login(ctx, in())
	if err != nil || !second.Replayed || second.AccountID != "" || second.FamilyID != "" {
		t.Fatalf("the same ticket again = %+v %v, want Replayed and nothing else", second, err)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM refresh_token WHERE account_id = $1`, first.AccountID); n != 1 {
		t.Errorf("%d refresh rows, want 1: the replay started a session", n)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM identity_binding WHERE method = 'steam' AND external_id = $1 AND display_hint = $1`, steamID); n != 1 {
		t.Errorf("the binding has no display hint")
	}
}
