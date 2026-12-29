package store_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
)

// create is one call into the store under the fixture's rules.
func (f fixture) create(t *testing.T, req entitlement.CreateRequest) (entitlement.Entitlement, error) {
	t.Helper()
	return f.ent.Create(f.ctx, req)
}

// mustCreate creates an entitlement and fails the test if it is refused.
func (f fixture) mustCreate(t *testing.T, req entitlement.CreateRequest) entitlement.Entitlement {
	t.Helper()
	row, err := f.create(t, req)
	if err != nil {
		t.Fatalf("create %s/%s: %v", req.Kind, req.Rule, err)
	}
	return row
}

// wallet is the player's coin balance as the ledger holds it, zero when no account exists yet.
// It is read from ledger_balance — the ledger's own record — rather than from the entitlement
// table, because "the claim paid" is a claim about money, not about a row being marked.
func (f fixture) wallet(t *testing.T, player uuid.UUID) int64 {
	t.Helper()
	var balance int64
	if err := f.db.Pool.QueryRow(f.ctx, `
		SELECT COALESCE(SUM(b.balance), 0)::bigint
		FROM ledger_account a JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid AND a.currency = 'coin'`,
		player.String()).Scan(&balance); err != nil {
		t.Fatalf("read wallet: %v", err)
	}
	return balance
}

// entriesFor is how many journal rows point at one entitlement. A claim appends two (the player
// and the faucet), so this is the count that proves a second claim paid nothing.
func (f fixture) entriesFor(t *testing.T, id uuid.UUID) int {
	t.Helper()
	var count int
	if err := f.db.Pool.QueryRow(f.ctx,
		`SELECT count(*)::int FROM ledger_entry WHERE ref = $1`, id.String()).Scan(&count); err != nil {
		t.Fatalf("count entries: %v", err)
	}
	return count
}

// rowCount is how many entitlement rows exist, whatever they are.
func (f fixture) rowCount(t *testing.T) int {
	t.Helper()
	var count int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*)::int FROM entitlement`).Scan(&count); err != nil {
		t.Fatalf("count entitlements: %v", err)
	}
	return count
}

func baseRequest(player uuid.UUID, kind string) entitlement.CreateRequest {
	return entitlement.CreateRequest{
		PlayerID:    player,
		Kind:        kind,
		Rule:        "match.default",
		Source:      "test",
		AvailableAt: time.Now().Add(-time.Minute),
	}
}

// TestUndeclaredKindIsRefusedAndCreatesNothing is the closed-by-default rule: a kind the instance
// never declared is a typo, and a typo must not mint a reward. Nothing is written, so the mistyped
// call leaves no row for a later reader to wonder about.
func TestUndeclaredKindIsRefusedAndCreatesNothing(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	_, err := f.create(t, baseRequest(player, "daily.boxx"))
	if !errors.Is(err, entitlement.ErrKindUnknown) {
		t.Fatalf("create of an undeclared kind: err = %v, want ErrKindUnknown", err)
	}
	if got := f.rowCount(t); got != 0 {
		t.Fatalf("%d entitlement rows after a refused create, want 0", got)
	}
}

// TestRuleMustNameAConfiguredClass: the row's rule is a reward class, not a free-form string. A
// class the rules do not hold would be refused at claim time by the ledger; refusing it here keeps
// a row from being stored that can never be paid.
func TestRuleMustNameAConfiguredClass(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	req := baseRequest(player, "daily.box")
	req.Rule = "no.such.class"
	if _, err := f.create(t, req); !errors.Is(err, entitlement.ErrClassUnknown) {
		t.Fatalf("create with an unknown rule class: err = %v, want ErrClassUnknown", err)
	}
	if got := f.rowCount(t); got != 0 {
		t.Fatalf("%d entitlement rows after a refused create, want 0", got)
	}
}

// TestEntitlementCapHoldsAndClaimFreesASlot: max_open counts *unclaimed* rows of the kind, so
// filling the kind refuses the next create and claiming one makes room again. The second half is
// the half that is easy to get wrong: a cap that counted every row ever created would lock a
// player out of a daily reward for good.
func TestEntitlementCapHoldsAndClaimFreesASlot(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	first := f.mustCreate(t, baseRequest(player, "daily.box"))
	second := f.mustCreate(t, baseRequest(player, "daily.box"))

	_, err := f.create(t, baseRequest(player, "daily.box"))
	if !errors.Is(err, entitlement.ErrCap) {
		t.Fatalf("create past the cap: err = %v, want ErrCap", err)
	}
	if got := f.rowCount(t); got != 2 {
		t.Fatalf("%d rows after the capped create was refused, want 2", got)
	}

	// A different kind has its own cap: event.mail is declared with none, so one row of it is
	// room regardless of how full daily.box is.
	if _, err := f.create(t, baseRequest(player, "event.mail")); err != nil {
		t.Fatalf("create of an uncapped kind: %v", err)
	}

	res, err := f.ent.Claim(f.ctx, first.ID, player)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if !res.Applied {
		t.Error("the first claim reports itself as not applied")
	}

	// One slot is free again, and the cap counts what is open: the third create lands while the
	// second row is still unclaimed.
	if _, err := f.create(t, baseRequest(player, "daily.box")); err != nil {
		t.Fatalf("create after a claim freed a slot: %v", err)
	}

	// Fill again and confirm the cap is still enforced rather than merely raised.
	if _, err := f.create(t, baseRequest(player, "daily.box")); !errors.Is(err, entitlement.ErrCap) {
		t.Fatalf("create over the cap again: err = %v, want ErrCap", err)
	}
	if second.ClaimedAt != nil {
		t.Error("an untouched entitlement reports itself as claimed")
	}
}

// TestClaimBeforeAvailableAtIsRefused: the timer is the point of the row, so a claim before it is
// refused with nothing paid and the row left claimable. The balance assertion is the one that
// matters — a refusal that still credited the wallet would be the whole feature inverted.
func TestClaimBeforeAvailableAtIsRefused(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	req := baseRequest(player, "daily.box")
	req.AvailableAt = time.Now().Add(time.Hour)
	row := f.mustCreate(t, req)

	if _, err := f.ent.Claim(f.ctx, row.ID, player); !errors.Is(err, entitlement.ErrNotReady) {
		t.Fatalf("claim before available_at: err = %v, want ErrNotReady", err)
	}
	if got := f.wallet(t, player); got != 0 {
		t.Errorf("balance = %d after a refused claim, want 0", got)
	}
	if got := f.entriesFor(t, row.ID); got != 0 {
		t.Errorf("%d journal rows after a refused claim, want 0", got)
	}

	// Still open, so the client keeps rendering it and the claim that arrives after the timer
	// pays exactly once.
	open, err := f.ent.List(f.ctx, player, false)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(open) != 1 || open[0].ID != row.ID || open[0].ClaimedAt != nil {
		t.Fatalf("open = %+v, want the unclaimed row", open)
	}
}

// TestClaimGrantsTheClassOnce: one claim pays the reward class exactly once — asserted against the
// ledger's balance and the journal, not against the row's flag — and a second claim neither pays
// again nor marks anything differently.
func TestClaimGrantsTheClassOnce(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()
	row := f.mustCreate(t, baseRequest(player, "daily.box"))

	res, err := f.ent.Claim(f.ctx, row.ID, player)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if !res.Applied {
		t.Error("the first claim reports itself as not applied")
	}
	if len(res.Balances) != 1 || res.Balances[0].Currency != "coin" || res.Balances[0].Balance != 100 {
		t.Errorf("balances = %+v, want one coin balance of 100 (match.default)", res.Balances)
	}
	if res.Items == nil {
		t.Error("items is nil, want an empty list so a client has one case and not two")
	}
	if got := f.wallet(t, player); got != 100 {
		t.Errorf("ledger balance = %d, want 100", got)
	}
	if got := f.entriesFor(t, row.ID); got != 2 {
		t.Errorf("%d journal rows for the claim, want 2 (the player's and the faucet's)", got)
	}

	if _, err := f.ent.Claim(f.ctx, row.ID, player); !errors.Is(err, entitlement.ErrClaimed) {
		t.Fatalf("second claim: err = %v, want ErrClaimed", err)
	}
	if got := f.wallet(t, player); got != 100 {
		t.Errorf("ledger balance = %d after a second claim, want 100", got)
	}
	if got := f.entriesFor(t, row.ID); got != 2 {
		t.Errorf("%d journal rows after a second claim, want 2", got)
	}

	// The row is claimed and has left the player's open list, which is what the client renders.
	open, err := f.ent.List(f.ctx, player, false)
	if err != nil {
		t.Fatalf("list open: %v", err)
	}
	if len(open) != 0 {
		t.Errorf("open = %+v after the claim, want none", open)
	}
	all, err := f.ent.List(f.ctx, player, true)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != 1 || all[0].ClaimedAt == nil {
		t.Errorf("all = %+v, want the one claimed row", all)
	}
}

// TestConcurrentClaimsGrantOnce is the case a flag alone cannot answer: two claims read the row as
// unclaimed at the same instant, so both reach the ledger. The ledger's key for the payout is
// derived from the entitlement, so its idempotency row lets exactly one of them pay and the other
// replays the stored result — no second lock, and no payout depending on who won a UPDATE.
func TestConcurrentClaimsGrantOnce(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()
	row := f.mustCreate(t, baseRequest(player, "daily.box"))

	const claims = 2
	start := make(chan struct{})
	var wg sync.WaitGroup
	applied := make([]bool, claims)
	errs := make([]error, claims)
	wg.Add(claims)
	for i := 0; i < claims; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			res, err := f.ent.Claim(f.ctx, row.ID, player)
			applied[i], errs[i] = res.Applied, err
		}(i)
	}
	close(start)
	wg.Wait()

	won := 0
	for i := 0; i < claims; i++ {
		switch {
		case errs[i] == nil && applied[i]:
			won++
		case errs[i] == nil && !applied[i]:
			// The loser of the ledger race: it saw the payment it lost to.
		case errors.Is(errs[i], entitlement.ErrClaimed):
			// The narrower race: the winner had already stamped the row before this claim
			// read it. Refused rather than replayed, and equally unpaid.
		default:
			t.Errorf("claim %d: %v", i, errs[i])
		}
	}
	if won != 1 {
		t.Errorf("%d claims paid, want exactly 1", won)
	}
	if got := f.wallet(t, player); got != 100 {
		t.Errorf("ledger balance = %d, want 100 (one match.default)", got)
	}
	if got := f.entriesFor(t, row.ID); got != 2 {
		t.Errorf("%d journal rows, want 2", got)
	}
}

// TestCreateIsIdempotentOnItsKey: a caller that retries a create after a lost response gets the
// entitlement it already made, not a second reward. The same key for a different kind is refused
// rather than answered with the other row, whose kind the caller did not ask for.
func TestCreateIsIdempotentOnItsKey(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	req := baseRequest(player, "daily.box")
	req.Key = "crate-7"
	first := f.mustCreate(t, req)

	again := f.mustCreate(t, req)
	if again.ID != first.ID {
		t.Fatalf("second create with the same key made %s, want %s", again.ID, first.ID)
	}
	if got := f.rowCount(t); got != 1 {
		t.Fatalf("%d rows after two creates with one key, want 1", got)
	}

	// A key is unique per player: the same key for another player is another entitlement.
	other := f.mustCreate(t, func() entitlement.CreateRequest {
		r := req
		r.PlayerID = uuid.New()
		return r
	}())
	if other.ID == first.ID {
		t.Error("two players share one entitlement row")
	}

	// Reusing the key for a different kind is a conflict, not a silent answer with the old row.
	changed := req
	changed.Kind = "event.mail"
	if _, err := f.create(t, changed); !errors.Is(err, entitlement.ErrKeyReused) {
		t.Fatalf("same key, different kind: err = %v, want ErrKeyReused", err)
	}
}

// TestMetaIsOpaqueAndSurvivesTheRoundTrip is the property that makes this generic rather than one
// more per-feature table: meta is stored and returned without being decoded, so an instance can
// put whatever its feature needs in it — including keys that look like fields of this row.
//
// A key named `amount` is the sharpest version of that: it changes nothing, because the amount is
// the reward class's.
func TestMetaIsOpaqueAndSurvivesTheRoundTrip(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	// Arbitrary nesting: objects in arrays in objects, a null, a float, an escaped character and
	// a key that deliberately collides with a column this table has.
	sent := `{"amount":999999,"nested":{"deep":[1,2,{"deeper":null}],"flag":false},` +
		`"note":"\u00e9t\u00e9","ratio":1.5,"rule":"not.a.class"}`
	req := baseRequest(player, "daily.box")
	req.Meta = json.RawMessage(sent)
	row := f.mustCreate(t, req)

	// Nothing was dropped and nothing was reinterpreted: the value that comes back is the value
	// that went in.
	var want, got any
	if err := json.Unmarshal([]byte(sent), &want); err != nil {
		t.Fatalf("decode the sent meta: %v", err)
	}
	if err := json.Unmarshal(row.Meta, &got); err != nil {
		t.Fatalf("decode the returned meta: %v", err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Errorf("meta round-trip = %s, want %s", row.Meta, sent)
	}

	// And nothing about it reached the money: `amount` and `rule` in meta are data, not
	// instructions.
	if _, err := f.ent.Claim(f.ctx, row.ID, player); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if got := f.wallet(t, player); got != 100 {
		t.Errorf("ledger balance = %d, want 100 — a meta field named amount must not pay", got)
	}

	// Read back through a fresh query, not from the row the insert returned: jsonb is what the
	// next reader will see. A document already in jsonb's canonical form comes back byte for
	// byte, which is the strongest promise a jsonb column can make; any other document comes back
	// as the same value (asserted above). Nothing in this service re-encodes it either way.
	canonical := `{"a": {"b": [1, 2, {"c": null}]}, "z": "é"}`
	req2 := baseRequest(player, "event.mail")
	req2.Meta = json.RawMessage(canonical)
	row2 := f.mustCreate(t, req2)

	read, err := f.ent.List(f.ctx, player, false)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var found bool
	for _, r := range read {
		if r.ID == row2.ID {
			found = true
			if !bytes.Equal(r.Meta, []byte(canonical)) {
				t.Errorf("canonical meta came back as %s, want %s", r.Meta, canonical)
			}
		}
	}
	if !found {
		t.Fatal("the second entitlement is not in the player's open list")
	}
}
