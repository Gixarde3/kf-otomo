package store_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// The rules the tests run under: one currency, one 100-coin class, a ceiling of 250 coins per
// player per 24 h — low enough that three grants cross it — and the two entitlement kinds the
// entitlement tests create: one capped, one declared without a cap.
const (
	testCurrencies   = "coin"
	testClasses      = `{"match.default":[{"currency":"coin","amount":100}]}`
	testCeilings     = `[{"faucet":"*","currency":"coin","amount":250,"window":"24h"}]`
	testEntitlements = `{"daily.box":{"max_open":2},"event.mail":{}}`
)

// fixture is one test's ledger over a truncated database.
type fixture struct {
	db     *store.DB
	ledger *store.Ledger
	ent    *store.Entitlements
	ctx    context.Context
	rules  *rules.Set
}

func newFixture(t *testing.T, ceilings string) fixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)

	r, err := rules.LoadEnvWithEntitlements(testCurrencies, "", testClasses, ceilings, testEntitlements)
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	l := store.NewLedger(db, func() *rules.Set { return r }, nil)
	return fixture{db: db, ctx: ctx, rules: r, ledger: l, ent: store.NewEntitlements(db, func() *rules.Set { return r }, l)}
}

// grant pays the default class to player under key.
func (f fixture) grant(t *testing.T, player uuid.UUID, key string) (ledger.Result, error) {
	t.Helper()
	return f.ledger.Grant(f.ctx, ledger.GrantRequest{
		PlayerID: player, Key: key, Op: ledger.OpGrant, Reason: "test", Class: "match.default",
	})
}

// balanceOf reads a player's cached balance in coin, and fails when the account is missing.
func (f fixture) balanceOf(t *testing.T, player uuid.UUID) int64 {
	t.Helper()
	var balance int64
	err := f.db.Pool.QueryRow(f.ctx, `
		SELECT b.balance
		FROM ledger_account a JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid AND a.currency = 'coin'`,
		player.String()).Scan(&balance)
	if err != nil {
		t.Fatalf("read balance: %v", err)
	}
	return balance
}

// entryCount is how many journal rows exist, and entrySum their total delta.
func (f fixture) entryCount(t *testing.T) (count int, sum int64) {
	t.Helper()
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*)::int, COALESCE(SUM(delta), 0)::bigint FROM ledger_entry`).
		Scan(&count, &sum); err != nil {
		t.Fatalf("count entries: %v", err)
	}
	return count, sum
}

// TestGrantAppendsBothSidesOfThePair is the base shape of a grant: two entries sharing one
// transaction id, a positive one on the player and the negative one on the faucet, and a cached
// balance that already equals the sum of the player's entries.
func TestGrantAppendsBothSidesOfThePair(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	res, err := f.grant(t, player, "grant-1")
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if res.Replayed {
		t.Error("the first call reports itself as a replay")
	}
	if len(res.Entries) != 2 {
		t.Fatalf("entries = %d, want 2 (the player's and the faucet's)", len(res.Entries))
	}
	if res.Entries[0].TxnID != res.Entries[1].TxnID {
		t.Error("the two entries of one grant carry different txn ids")
	}
	if res.Entries[0].Delta != 100 || res.Entries[1].Delta != -100 {
		t.Errorf("deltas = %d/%d, want +100/-100", res.Entries[0].Delta, res.Entries[1].Delta)
	}
	if got := f.balanceOf(t, player); got != 100 {
		t.Errorf("balance = %d, want 100", got)
	}
	if len(res.Balances) != 1 || res.Balances[0].Balance != 100 {
		t.Errorf("balances = %+v, want one coin balance of 100", res.Balances)
	}
}

// TestGrantIsIdempotent is EC-B2's first acceptance criterion: the same key twice moves money
// exactly once, and the second answer is the first one's.
func TestGrantIsIdempotent(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	first, err := f.grant(t, player, "same-key")
	if err != nil {
		t.Fatalf("first grant: %v", err)
	}
	countAfterFirst, _ := f.entryCount(t)

	second, err := f.grant(t, player, "same-key")
	if err != nil {
		t.Fatalf("replayed grant: %v", err)
	}
	if !second.Replayed {
		t.Error("the second call does not report itself as a replay")
	}
	if count, _ := f.entryCount(t); count != countAfterFirst {
		t.Errorf("entries after the replay = %d, want %d: a replay appends nothing", count, countAfterFirst)
	}
	if got := f.balanceOf(t, player); got != 100 {
		t.Errorf("balance = %d, want 100: the replay moved money again", got)
	}
	if first.Balances[0].Balance != second.Balances[0].Balance || len(second.Entries) != 2 {
		t.Errorf("the replay answered %+v, want the original %+v", second, first)
	}
}

// TestGrantKeyReuseRefused: the same key under a different operation is refused rather than
// answered with the other operation's result, which would be a lie about what happened.
func TestGrantKeyReuseRefused(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	if _, err := f.grant(t, player, "shared-key"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	_, err := f.ledger.SpendDebit(f.ctx, ledger.SpendRequest{
		PlayerID: player, Key: "shared-key", Reason: "test",
		Costs: []ledger.Cost{{Currency: "coin", Amount: 10}},
	})
	if !errors.Is(err, ledger.ErrIdempotencyReuse) {
		t.Fatalf("err = %v, want ErrIdempotencyReuse", err)
	}
	if got := f.balanceOf(t, player); got != 100 {
		t.Errorf("balance = %d, want 100: the refused spend moved money", got)
	}
}

// TestGrantStormOnOneKey is EC-B2's retry storm: 24 concurrent calls with one key pay once.
func TestGrantStormOnOneKey(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()

	const n = 24
	var wg sync.WaitGroup
	results := make([]ledger.Result, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = f.grant(t, player, "storm-key")
		}(i)
	}
	wg.Wait()

	applied := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
		if !results[i].Replayed {
			applied++
		}
		if len(results[i].Balances) != 1 || results[i].Balances[0].Balance != 100 {
			t.Fatalf("call %d answered balances %+v, want 100: the storm was answered inconsistently", i, results[i].Balances)
		}
	}
	if applied != 1 {
		t.Errorf("%d calls reported themselves as the original, want exactly 1", applied)
	}
	if got := f.balanceOf(t, player); got != 100 {
		t.Errorf("balance = %d, want 100", got)
	}
	if count, sum := f.entryCount(t); count != 2 || sum != 0 {
		t.Errorf("entries = %d (sum %d), want 2 and 0: a storm must append one pair, and every pair must balance", count, sum)
	}
}

// TestSpendRefusesWithoutPartialWrite: a spend larger than the balance moves nothing at all — not
// even the entries that would have been written before the refusal.
func TestSpendRefusesWithoutPartialWrite(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()
	if _, err := f.grant(t, player, "seed"); err != nil {
		t.Fatalf("seed grant: %v", err)
	}
	before, _ := f.entryCount(t)

	_, err := f.ledger.SpendDebit(f.ctx, ledger.SpendRequest{
		PlayerID: player, Key: "too-much", Reason: "test",
		Costs: []ledger.Cost{{Currency: "coin", Amount: 101}},
	})
	if !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("err = %v, want ErrInsufficientFunds", err)
	}
	if after, _ := f.entryCount(t); after != before {
		t.Errorf("entries = %d after a refused spend, want %d", after, before)
	}
	if got := f.balanceOf(t, player); got != 100 {
		t.Errorf("balance = %d, want 100", got)
	}

	// And the key is not burned by the refusal: the same key for an affordable spend works.
	if _, err := f.ledger.SpendDebit(f.ctx, ledger.SpendRequest{
		PlayerID: player, Key: "too-much", Reason: "test",
		Costs: []ledger.Cost{{Currency: "coin", Amount: 40}},
	}); err != nil {
		t.Fatalf("the same key after a refused call: %v", err)
	}
	if got := f.balanceOf(t, player); got != 60 {
		t.Errorf("balance = %d, want 60", got)
	}
}

// TestSpendStormNeverGoesNegative is the second half of EC-B2's race criterion: 24 concurrent
// spends of 10 against a balance of 100 let exactly ten through, and none of them takes the
// account below zero.
func TestSpendStormNeverGoesNegative(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()
	if _, err := f.grant(t, player, "seed"); err != nil {
		t.Fatalf("seed grant: %v", err)
	}

	const n = 24
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = f.ledger.SpendDebit(f.ctx, ledger.SpendRequest{
				PlayerID: player, Key: fmt.Sprintf("spend-%d", i), Reason: "storm",
				Costs: []ledger.Cost{{Currency: "coin", Amount: 10}},
			})
		}(i)
	}
	wg.Wait()

	ok, insufficient, other := 0, 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ledger.ErrInsufficientFunds):
			insufficient++
		default:
			other++
			t.Errorf("call %d failed unexpectedly: %v", i, err)
		}
	}
	if ok != 10 || insufficient != 14 || other != 0 {
		t.Errorf("outcomes = %d ok / %d insufficient / %d other, want 10 / 14 / 0", ok, insufficient, other)
	}
	if got := f.balanceOf(t, player); got != 0 {
		t.Errorf("balance = %d, want 0", got)
	}

	// The cache must equal the journal for the player's account, and no row may be negative.
	var cached, entries int64
	if err := f.db.Pool.QueryRow(f.ctx, `
		SELECT b.balance, (SELECT COALESCE(SUM(e.delta), 0) FROM ledger_entry e WHERE e.account_id = a.id)
		FROM ledger_account a JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid`, player.String()).Scan(&cached, &entries); err != nil {
		t.Fatalf("compare balance with entries: %v", err)
	}
	if cached != entries {
		t.Errorf("cached balance %d != sum of entries %d", cached, entries)
	}
	// No player account may be negative. System accounts may: a faucet's balance is minus
	// everything it has paid out.
	var negatives int
	if err := f.db.Pool.QueryRow(f.ctx, `
		SELECT count(*)::int FROM ledger_balance b JOIN ledger_account a ON a.id = b.account_id
		WHERE b.balance < 0 AND a.owner_kind = 'player'`).Scan(&negatives); err != nil {
		t.Fatalf("count negative balances: %v", err)
	}
	if negatives != 0 {
		t.Errorf("%d negative player balances, want 0", negatives)
	}
}

// TestPlayerBalanceCannotGoNegativeEvenDirectly: the invariant is the database's, not only the
// code path's — an UPDATE that would take a player's account below zero is refused by the table.
func TestPlayerBalanceCannotGoNegativeEvenDirectly(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()
	if _, err := f.grant(t, player, "seed"); err != nil {
		t.Fatalf("seed grant: %v", err)
	}
	_, err := f.db.Pool.Exec(f.ctx, `
		UPDATE ledger_balance SET balance = -1
		WHERE account_id = (SELECT id FROM ledger_account WHERE owner_kind = 'player' AND owner_id = $1::uuid)`,
		player.String())
	if err == nil {
		t.Fatal("a player balance was set to -1; the table does not guard it")
	}
	if got := f.balanceOf(t, player); got != 100 {
		t.Errorf("balance = %d, want 100", got)
	}
}

// TestLedgerEntryIsAppendOnly: the journal refuses change at the table, where no application bug
// can bypass it.
func TestLedgerEntryIsAppendOnly(t *testing.T) {
	f := newFixture(t, testCeilings)
	if _, err := f.grant(t, uuid.New(), "seed"); err != nil {
		t.Fatalf("seed grant: %v", err)
	}
	if _, err := f.db.Pool.Exec(f.ctx, `UPDATE ledger_entry SET delta = 1`); err == nil {
		t.Error("ledger_entry accepted an UPDATE")
	}
	if _, err := f.db.Pool.Exec(f.ctx, `DELETE FROM ledger_entry`); err == nil {
		t.Error("ledger_entry accepted a DELETE")
	}
	if count, _ := f.entryCount(t); count != 2 {
		t.Errorf("entries = %d, want 2: something changed the journal", count)
	}
}

// TestBudgetCeilingRefuses is T3: a faucet may not pay one player past its rolling-window
// ceiling, and the grant that would is refused with nothing written.
func TestBudgetCeilingRefuses(t *testing.T) {
	f := newFixture(t, testCeilings) // 250 per 24 h, class pays 100
	player := uuid.New()

	for i := range 2 {
		if _, err := f.grant(t, player, fmt.Sprintf("under-%d", i)); err != nil {
			t.Fatalf("grant %d under the ceiling: %v", i, err)
		}
	}
	before, _ := f.entryCount(t)

	_, err := f.grant(t, player, "over-the-ceiling")
	if !errors.Is(err, ledger.ErrBudgetExceeded) {
		t.Fatalf("err = %v, want ErrBudgetExceeded", err)
	}
	if got := f.balanceOf(t, player); got != 200 {
		t.Errorf("balance = %d, want 200: the refused grant moved money", got)
	}
	if after, _ := f.entryCount(t); after != before {
		t.Errorf("entries = %d, want %d: the refused grant wrote a partial pair", after, before)
	}
	var budgetRows int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*)::int FROM ledger_budget`).Scan(&budgetRows); err != nil {
		t.Fatalf("count budget rows: %v", err)
	}
	if budgetRows != 2 {
		t.Errorf("budget rows = %d, want 2", budgetRows)
	}
}

// TestBudgetCeilingIsNotSharedAcrossPlayers: the ceiling is per player, which is what makes it a
// budget rather than a stock.
func TestBudgetCeilingIsNotSharedAcrossPlayers(t *testing.T) {
	f := newFixture(t, testCeilings)
	for i := range 2 {
		if _, err := f.grant(t, uuid.New(), fmt.Sprintf("player-a-%d", i)); err != nil {
			t.Fatalf("player A grant %d: %v", i, err)
		}
	}
	if _, err := f.grant(t, uuid.New(), "player-b-0"); err != nil {
		t.Fatalf("player B's first grant was refused by player A's budget: %v", err)
	}
}

// TestLootRequiresAnObservedMatch is T1: a match reward for a match the platform never recorded
// is refused, and the retry after the record exists is paid.
func TestLootRequiresAnObservedMatch(t *testing.T) {
	f := newFixture(t, testCeilings)
	player, match := uuid.New(), uuid.New()

	loot := func() (ledger.Result, error) {
		return f.ledger.Grant(f.ctx, ledger.GrantRequest{
			PlayerID: player, Key: match.String(), Op: ledger.OpLoot, Reason: "match_reward",
			Ref: match.String(), Class: "match.default", MatchID: match,
		})
	}

	if _, err := loot(); !errors.Is(err, ledger.ErrMatchNotObserved) {
		t.Fatalf("unobserved match: err = %v, want ErrMatchNotObserved", err)
	}
	if count, _ := f.entryCount(t); count != 0 {
		t.Fatalf("entries = %d after a refused claim, want 0", count)
	}

	if err := f.db.ObserveMatch(f.ctx, store.MatchClaim{
		MatchID: match, PlayerID: player, Source: "test",
	}); err != nil {
		t.Fatalf("ObserveMatch: %v", err)
	}

	first, err := loot()
	if err != nil {
		t.Fatalf("observed match: %v", err)
	}
	if first.Replayed || first.Balances[0].Balance != 100 {
		t.Errorf("first loot = %+v, want a fresh 100", first)
	}

	second, err := loot()
	if err != nil {
		t.Fatalf("retried loot: %v", err)
	}
	if !second.Replayed {
		t.Error("the retried callback was not a replay: a retried match-end call would pay twice")
	}
	if got := f.balanceOf(t, player); got != 100 {
		t.Errorf("balance = %d, want 100", got)
	}

	// A different player in the same match has no claim of their own.
	_, err = f.ledger.Grant(f.ctx, ledger.GrantRequest{
		PlayerID: uuid.New(), Key: match.String(), Op: ledger.OpLoot, Reason: "match_reward",
		Class: "match.default", MatchID: match,
	})
	if !errors.Is(err, ledger.ErrMatchNotObserved) {
		t.Errorf("another player's claim on the same match: err = %v, want ErrMatchNotObserved", err)
	}
}

// TestUnknownRewardClassIsRefused is T2 at the ledger boundary: the class is looked up before
// anything is written, and an unknown one pays nothing.
func TestUnknownRewardClassIsRefused(t *testing.T) {
	f := newFixture(t, testCeilings)
	_, err := f.ledger.Grant(f.ctx, ledger.GrantRequest{
		PlayerID: uuid.New(), Key: "unknown-class", Op: ledger.OpGrant, Reason: "test", Class: "no.such.class",
	})
	if !errors.Is(err, ledger.ErrUnknownRewardClass) {
		t.Fatalf("err = %v, want ErrUnknownRewardClass", err)
	}
	if count, _ := f.entryCount(t); count != 0 {
		t.Errorf("entries = %d, want 0", count)
	}
}

// TestReconcileDetectsCorruption is EC-B2's reconciliation requirement and EC-B9's alarm source:
// a cache that no longer equals its entries is found, named, and counted.
func TestReconcileDetectsCorruption(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()
	if _, err := f.grant(t, player, "seed"); err != nil {
		t.Fatalf("seed grant: %v", err)
	}

	clean, err := f.db.Reconcile(f.ctx)
	if err != nil {
		t.Fatalf("Reconcile on a healthy ledger: %v", err)
	}
	if len(clean) != 0 {
		t.Fatalf("Reconcile found %+v on a healthy ledger, want nothing", clean)
	}

	// Corruption the way a bug would produce it: the cache drifts, the journal does not.
	if _, err := f.db.Pool.Exec(f.ctx, `
		UPDATE ledger_balance SET balance = balance + 25
		WHERE account_id = (SELECT id FROM ledger_account WHERE owner_kind = 'player' AND owner_id = $1::uuid)`,
		player.String()); err != nil {
		t.Fatalf("corrupt the cache: %v", err)
	}

	found, err := f.db.Reconcile(f.ctx)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(found) != 1 {
		t.Fatalf("Reconcile found %d imbalances, want 1: %+v", len(found), found)
	}
	if found[0].Cached != 125 || found[0].Entries != 100 {
		t.Errorf("imbalance = %+v, want cached 125 and entries 100", found[0])
	}
	if found[0].OwnerKind != "player" || found[0].Currency != "coin" {
		t.Errorf("imbalance names %s/%s, want player/coin", found[0].OwnerKind, found[0].Currency)
	}
}

// TestWalletListsOnlyThatPlayersAccounts: the wallet is read from the token's subject, so one
// player's call cannot return another's money.
func TestWalletListsOnlyThatPlayersAccounts(t *testing.T) {
	f := newFixture(t, testCeilings)
	mine, theirs := uuid.New(), uuid.New()
	if _, err := f.grant(t, mine, "a"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	if _, err := f.grant(t, theirs, "b"); err != nil {
		t.Fatalf("grant: %v", err)
	}

	balances, err := f.ledger.Wallet(f.ctx, mine)
	if err != nil {
		t.Fatalf("Wallet: %v", err)
	}
	if len(balances) != 1 || balances[0].Currency != "coin" || balances[0].Balance != 100 {
		t.Errorf("wallet = %+v, want one coin balance of 100", balances)
	}

	empty, err := f.ledger.Wallet(f.ctx, uuid.New())
	if err != nil {
		t.Fatalf("Wallet for a stranger: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("a player with no account has balances %+v, want none", empty)
	}
}

// TestReconcileNamesThePlayerWhoOwnsTheAccount: a player account carries its owner in the same row
// the imbalance is found in, and a system account, which no player owns, carries none.
func TestReconcileNamesThePlayerWhoOwnsTheAccount(t *testing.T) {
	f := newFixture(t, testCeilings)
	mine, other := uuid.New(), uuid.New()
	for i, p := range []uuid.UUID{mine, other} {
		if _, err := f.grant(t, p, "seed-"+strconv.Itoa(i)); err != nil {
			t.Fatalf("seed grant: %v", err)
		}
	}
	// Drift this player's cache and the faucet's, leaving the other player healthy.
	if _, err := f.db.Pool.Exec(f.ctx, `
		UPDATE ledger_balance SET balance = balance + 7
		WHERE account_id IN (SELECT id FROM ledger_account
		                     WHERE (owner_kind = 'player' AND owner_id = $1::uuid) OR owner_kind = 'system:faucet')`,
		mine.String()); err != nil {
		t.Fatalf("corrupt the cache: %v", err)
	}

	found, err := f.db.Reconcile(f.ctx)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var sawPlayer, sawSystem bool
	for _, im := range found {
		switch im.OwnerKind {
		case "player":
			sawPlayer = true
			if im.PlayerID == nil || *im.PlayerID != mine {
				t.Errorf("player account %s: PlayerID = %v, want %s", im.AccountID, im.PlayerID, mine)
			}
		case "system:faucet":
			sawSystem = true
			if im.PlayerID != nil {
				t.Errorf("system account %s: PlayerID = %v, want nil", im.AccountID, im.PlayerID)
			}
		default:
			t.Errorf("unexpected imbalance %+v", im)
		}
	}
	if !sawPlayer || !sawSystem || len(found) != 2 {
		t.Fatalf("found %+v, want exactly the player and the faucet account", found)
	}
}
