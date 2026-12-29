package store_test

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// The ledger's concurrency tests. Each releases all its callers at once from a closed channel and
// asserts outcomes that are the same under every interleaving (exact counts, not "at most"),
// then the ledger's invariants. They run against Postgres through the store, which is the layer
// the HTTP handlers call straight into; the handlers add no locking of their own.
// The existing storm tests (TestGrantStormOnOneKey, TestSpendStormNeverGoesNegative,
// TestConcurrentPurchasesRespectTheLimit) cover one key, one balance and one limit; these cover
// what they do not: an unlimited offer racing a balance, gacha with pity, loot per match, and a
// replay storm for purchase and roll.

// race runs fn(i) for i in [0,n) with every goroutine released together.
func race(n int, fn func(i int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			fn(i)
		}(i)
	}
	close(start)
	wg.Wait()
}

// TestConcurrentPurchasesNeverOverdraw: 40 callers race to buy a 100-coin offer with 350 coin
// behind it: exactly 3 succeed, the rest are refused for funds, the balance
// ends at 50 and the three tickets exist.
func TestConcurrentPurchasesNeverOverdraw(t *testing.T) {
	e := newEcon(t)
	player := uuid.New()
	// 350 coin: 3 grants of 100 plus one of 25 plus one of 25.
	for i, class := range []string{"match.default", "match.default", "match.default", "loot.small", "loot.small"} {
		if _, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{
			PlayerID: player, Key: fmt.Sprintf("seed-%d", i), Op: ledger.OpGrant, Reason: "test", Class: class}); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.balance(t, player, "coin"); got != 350 {
		t.Fatalf("setup: balance %d, want 350", got)
	}

	const callers = 40
	errs := make([]error, callers)
	race(callers, func(i int) {
		_, errs[i] = e.ledger.Purchase(e.ctx, ledger.PurchaseRequest{
			PlayerID: player, OfferID: "ticket.one", Quantity: 1, Key: fmt.Sprintf("buy-%d", i)})
	})

	wins, refused := 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ledger.ErrInsufficientFunds):
			refused++
		default:
			t.Errorf("caller %d: unexpected error %v", i, err)
		}
	}
	if wins != 3 || refused != callers-3 {
		t.Errorf("%d purchases succeeded and %d were refused, want exactly 3 and %d", wins, refused, callers-3)
	}
	if got := e.balance(t, player, "coin"); got != 50 {
		t.Errorf("coin = %d, want 50 (350 - 3x100): an overdraft or a double charge", got)
	}
	if got := e.balance(t, player, "ticket"); got != 3 {
		t.Errorf("ticket = %d, want 3", got)
	}
	if n := e.count(t, `SELECT count(*) FROM offer_purchase WHERE player_id = $1::uuid`, player.String()); n != 3 {
		t.Errorf("%d purchase rows, want 3", n)
	}
	e.assertLedgerSound(t, "after the purchase race")
}

// TestConcurrentPurchasesOfMixedQuantities: callers asking for 1, 2 and 3 tickets at once cannot
// jointly spend more than the player holds, and what was spent is exactly what was delivered.
func TestConcurrentPurchasesOfMixedQuantities(t *testing.T) {
	e := newEcon(t)
	player := uuid.New()
	e.fund(t, player, 1) // 100000 coin
	// Spend down to 1000 coin so the race is over a scarce balance.
	if _, err := e.ledger.SpendDebit(e.ctx, ledger.SpendRequest{
		PlayerID: player, Key: "burn", Reason: "test", Costs: []ledger.Cost{{Currency: "coin", Amount: 99000}}}); err != nil {
		t.Fatal(err)
	}

	const callers = 30 // quantities cycle 1,2,3: 60 tickets wanted, 10 affordable
	qty := func(i int) int64 { return int64(i%3) + 1 }
	errs := make([]error, callers)
	race(callers, func(i int) {
		_, errs[i] = e.ledger.Purchase(e.ctx, ledger.PurchaseRequest{
			PlayerID: player, OfferID: "ticket.one", Quantity: qty(i), Key: fmt.Sprintf("mix-%d", i)})
	})

	var bought int64
	for i, err := range errs {
		switch {
		case err == nil:
			bought += qty(i)
		case errors.Is(err, ledger.ErrInsufficientFunds):
		default:
			t.Errorf("caller %d: %v", i, err)
		}
	}
	coin, tickets := e.balance(t, player, "coin"), e.balance(t, player, "ticket")
	if tickets != bought {
		t.Errorf("tickets = %d but the successful callers asked for %d", tickets, bought)
	}
	if coin != 1000-bought*100 || coin < 0 {
		t.Errorf("coin = %d, want %d (1000 - 100 x %d bought)", coin, 1000-bought*100, bought)
	}
	e.assertLedgerSound(t, "after the mixed-quantity race")
}

// TestConcurrentReplayedPurchaseChargesOnce: 16 retries of one purchase key charge once and
// answer one result.
func TestConcurrentReplayedPurchaseChargesOnce(t *testing.T) {
	e := newEcon(t)
	player := uuid.New()
	e.fund(t, player, 1)

	const callers = 16
	results := make([]ledger.PurchaseResult, callers)
	errs := make([]error, callers)
	race(callers, func(i int) {
		results[i], errs[i] = e.ledger.Purchase(e.ctx, ledger.PurchaseRequest{
			PlayerID: player, OfferID: "ticket.one", Quantity: 2, Key: "same-purchase"})
	})

	applied := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if !results[i].Replayed {
			applied++
		}
		if !reflect.DeepEqual(results[i].Entries, results[0].Entries) || !reflect.DeepEqual(results[i].Balances, results[0].Balances) {
			t.Errorf("caller %d answered %+v, caller 0 answered %+v", i, results[i], results[0])
		}
	}
	if applied != 1 {
		t.Errorf("%d callers were the original, want exactly 1", applied)
	}
	if got := e.balance(t, player, "coin"); got != 100000-200 {
		t.Errorf("coin = %d, want 99800: charged once for 2 tickets", got)
	}
	if got := e.balance(t, player, "ticket"); got != 2 {
		t.Errorf("ticket = %d, want 2", got)
	}
	e.assertLedgerSound(t, "after the replay storm")
}

// ticketsFor gives a player n tickets by buying them, so the roll tests start from a ledger that
// has been through the purchase path.
func (e *econ) ticketsFor(t testing.TB, player uuid.UUID, n int64) {
	t.Helper()
	e.fund(t, player, 1)
	for left := n; left > 0; {
		q := min(left, ledger.MaxPurchaseQuantity)
		if _, err := e.ledger.Purchase(e.ctx, ledger.PurchaseRequest{
			PlayerID: player, OfferID: "ticket.one", Quantity: q, Key: fmt.Sprintf("tickets-%d", left)}); err != nil {
			t.Fatalf("buy tickets: %v", err)
		}
		left -= q
	}
}

// TestConcurrentRollsKeepPityConsistent: 30 concurrent single rolls by one player, who holds 30
// tickets, with a draw source that always lands on the first (common) entry. Pity is 4, so the
// 5th, 10th, ... draws in the serialized order are forced onto the rare entries. Whatever order
// the rolls commit in, the counter values they report are exactly 1,2,3,4,0 six times over, six
// draws are forced, every roll paid one ticket, and the money moved is what the draws say.
func TestConcurrentRollsKeepPityConsistent(t *testing.T) {
	e := newEcon(t)
	e.ledger.WithDrawSource(func(int64) int64 { return 0 })
	player := uuid.New()
	const rolls = 30
	e.ticketsFor(t, player, rolls)

	results := make([]ledger.RollResult, rolls)
	errs := make([]error, rolls)
	race(rolls, func(i int) {
		results[i], errs[i] = e.ledger.Roll(e.ctx, ledger.RollRequest{
			PlayerID: player, PoolID: "gem", Count: 1, Key: fmt.Sprintf("roll-%d", i)})
	})

	var pities []int
	forced, dups := 0, 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("roll %d: %v", i, errs[i])
		}
		pities = append(pities, int(results[i].Pity))
		for _, d := range results[i].Draws {
			if d.FromPity {
				forced++
				if d.Rarity != "rare" {
					t.Errorf("roll %d: a pity draw dropped %q (%s)", i, d.Item, d.Rarity)
				}
			}
			if d.Duplicate {
				dups++
			}
		}
	}
	sort.Ints(pities)
	want := make([]int, 0, rolls)
	for c := 0; c < rolls/(invPityAfter+1); c++ {
		for p := 0; p <= invPityAfter; p++ {
			want = append(want, p)
		}
	}
	sort.Ints(want)
	if !reflect.DeepEqual(pities, want) {
		t.Errorf("pity counters reported by the rolls = %v, want each of 0..%d exactly %d times: two rolls read the same counter", pities, invPityAfter, rolls/(invPityAfter+1))
	}
	if forced != 6 {
		t.Errorf("%d forced draws, want 6", forced)
	}
	if misses := e.count(t, `SELECT misses FROM gacha_pity WHERE player_id = $1::uuid AND pool_id = 'gem'`, player.String()); misses != 0 {
		t.Errorf("final pity = %d, want 0 (30 draws = 6 complete cycles)", misses)
	}
	if got := e.balance(t, player, "ticket"); got != 0 {
		t.Errorf("tickets left = %d, want 0: every roll is charged exactly once", got)
	}
	if n := e.count(t, `SELECT count(*) FROM gacha_roll WHERE player_id = $1::uuid`, player.String()); n != rolls {
		t.Errorf("%d roll rows, want %d", n, rolls)
	}
	// The one new rare is kept; the other five forced draws were duplicates and converted.
	if dups != 5 {
		t.Errorf("%d duplicates, want 5", dups)
	}
	if got := e.balance(t, player, "shard"); got != 25 {
		t.Errorf("shards = %d, want 25 (5 duplicates x 5)", got)
	}
	e.assertLedgerSound(t, "after the pity race")
}

// TestConcurrentRollsBeyondTheTicketsChargeExactlyOnce: 25 callers, 10 tickets: exactly 10 rolls
// happen, 15 are refused for funds, and nothing is half-done (no pity movement, no item, no row
// for a refused roll).
func TestConcurrentRollsBeyondTheTicketsChargeExactlyOnce(t *testing.T) {
	e := newEcon(t)
	e.ledger.WithDrawSource(func(int64) int64 { return 0 })
	player := uuid.New()
	e.ticketsFor(t, player, 10)

	const callers = 25
	errs := make([]error, callers)
	race(callers, func(i int) {
		_, errs[i] = e.ledger.Roll(e.ctx, ledger.RollRequest{
			PlayerID: player, PoolID: "gem", Count: 1, Key: fmt.Sprintf("roll-%d", i)})
	})
	wins, refused := 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ledger.ErrInsufficientFunds):
			refused++
		default:
			t.Errorf("caller %d: %v", i, err)
		}
	}
	if wins != 10 || refused != 15 {
		t.Errorf("%d rolls succeeded and %d were refused, want 10 and 15", wins, refused)
	}
	if got := e.balance(t, player, "ticket"); got != 0 {
		t.Errorf("tickets = %d, want 0", got)
	}
	if n := e.count(t, `SELECT count(*) FROM gacha_roll WHERE player_id = $1::uuid`, player.String()); n != 10 {
		t.Errorf("%d roll rows, want 10", n)
	}
	// 10 draws on a 5-cycle: two forced, so the counter is back at 0 and not advanced by a refusal.
	if misses := e.count(t, `SELECT misses FROM gacha_pity WHERE player_id = $1::uuid AND pool_id = 'gem'`, player.String()); misses != 0 {
		t.Errorf("pity = %d, want 0: a refused roll moved the counter", misses)
	}
	if n := e.count(t, `SELECT COALESCE(SUM(qty), 0) FROM inventory_item WHERE player_id = $1::uuid AND item_id = 'dust'`, player.String()); n != 8 {
		t.Errorf("dust = %d, want 8 (8 common draws of 10)", n)
	}
	e.assertLedgerSound(t, "after the oversubscribed roll race")
}

// TestConcurrentReplayedRollChargesOnce: 16 retries of one roll key charge one ticket, record
// one roll and all answer the same draws.
func TestConcurrentReplayedRollChargesOnce(t *testing.T) {
	e := newEcon(t)
	player := uuid.New()
	e.ticketsFor(t, player, 5)

	const callers = 16
	results := make([]ledger.RollResult, callers)
	errs := make([]error, callers)
	race(callers, func(i int) {
		results[i], errs[i] = e.ledger.Roll(e.ctx, ledger.RollRequest{
			PlayerID: player, PoolID: "gem", Count: 2, Key: "same-roll"})
	})
	applied := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if !results[i].Replayed {
			applied++
		}
		if !reflect.DeepEqual(results[i].Draws, results[0].Draws) || !reflect.DeepEqual(results[i].Entries, results[0].Entries) {
			t.Errorf("caller %d answered different draws or entries than caller 0", i)
		}
	}
	if applied != 1 {
		t.Errorf("%d callers were the original, want exactly 1", applied)
	}
	if got := e.balance(t, player, "ticket"); got != 3 {
		t.Errorf("tickets = %d, want 3 (5 - the 2 one roll costs)", got)
	}
	if n := e.count(t, `SELECT count(*) FROM gacha_roll WHERE player_id = $1::uuid`, player.String()); n != 1 {
		t.Errorf("%d roll rows, want 1", n)
	}
	e.assertLedgerSound(t, "after the roll replay storm")
}

func (e *econ) loot(player, match uuid.UUID) (ledger.Result, error) {
	return e.ledger.Grant(e.ctx, ledger.GrantRequest{
		PlayerID: player, Key: match.String(), Op: ledger.OpLoot, Reason: "match_reward",
		Ref: match.String(), Class: "match.default", MatchID: match})
}

// TestConcurrentLootForTheSameMatchPostsOnce: the match-end callback delivered 20 times at once
// for one (player, match) posts one pair of entries; every other delivery is the original's
// answer.
func TestConcurrentLootForTheSameMatchPostsOnce(t *testing.T) {
	e := newEcon(t)
	player, match := uuid.New(), uuid.New()
	if err := e.db.ObserveMatch(e.ctx, store.MatchClaim{MatchID: match, PlayerID: player, Source: "test"}); err != nil {
		t.Fatal(err)
	}

	const callers = 20
	results := make([]ledger.Result, callers)
	errs := make([]error, callers)
	race(callers, func(i int) { results[i], errs[i] = e.loot(player, match) })

	applied := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("delivery %d: %v", i, errs[i])
		}
		if !results[i].Replayed {
			applied++
		}
		if !reflect.DeepEqual(results[i].Entries, results[0].Entries) || !reflect.DeepEqual(results[i].Balances, results[0].Balances) {
			t.Errorf("delivery %d did not return the original result", i)
		}
	}
	if applied != 1 {
		t.Errorf("%d deliveries were the original, want exactly 1", applied)
	}
	if got := e.balance(t, player, "coin"); got != 100 {
		t.Errorf("coin = %d, want 100: one loot grant", got)
	}
	if n := e.count(t, `SELECT count(*) FROM ledger_entry WHERE reason = 'match_reward'`); n != 2 {
		t.Errorf("%d match_reward entries, want 2 (one pair)", n)
	}
	e.assertLedgerSound(t, "after the same-match loot race")
}

// TestConcurrentLootForTheSameMatchPaysEachParticipantOnce: one match, 12 participants, every
// participant's callback delivered 4 times concurrently: 12 payouts, each player paid once.
func TestConcurrentLootForTheSameMatchPaysEachParticipantOnce(t *testing.T) {
	e := newEcon(t)
	match := uuid.New()
	const players, dup = 12, 4
	ids := make([]uuid.UUID, players)
	for i := range ids {
		ids[i] = uuid.New()
		if err := e.db.ObserveMatch(e.ctx, store.MatchClaim{MatchID: match, PlayerID: ids[i], Source: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	errs := make([]error, players*dup)
	applied := make([]int, players)
	var mu sync.Mutex
	race(players*dup, func(i int) {
		r, err := e.loot(ids[i%players], match)
		mu.Lock()
		defer mu.Unlock()
		errs[i] = err
		if err == nil && !r.Replayed {
			applied[i%players]++
		}
	})
	for i, err := range errs {
		if err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}
	for i, id := range ids {
		if applied[i] != 1 {
			t.Errorf("player %d: %d originals, want 1", i, applied[i])
		}
		if got := e.balance(t, id, "coin"); got != 100 {
			t.Errorf("player %d: coin = %d, want 100", i, got)
		}
	}
	e.assertLedgerSound(t, "after the per-participant loot race")
}

// TestConcurrentLootForDifferentMatchesAllPost: 25 different matches for one player at once all
// pay (they are different keys on one hot balance), and the balance is exactly their sum.
func TestConcurrentLootForDifferentMatchesAllPost(t *testing.T) {
	e := newEcon(t)
	player := uuid.New()
	const matches = 25
	ids := make([]uuid.UUID, matches)
	for i := range ids {
		ids[i] = uuid.New()
		if err := e.db.ObserveMatch(e.ctx, store.MatchClaim{MatchID: ids[i], PlayerID: player, Source: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	errs := make([]error, matches)
	replayed := make([]bool, matches)
	race(matches, func(i int) {
		var r ledger.Result
		r, errs[i] = e.loot(player, ids[i])
		replayed[i] = r.Replayed
	})
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("match %d: %v", i, errs[i])
		}
		if replayed[i] {
			t.Errorf("match %d was answered as a replay of another match", i)
		}
	}
	if got := e.balance(t, player, "coin"); got != matches*100 {
		t.Errorf("coin = %d, want %d", got, matches*100)
	}
	if n := e.count(t, `SELECT count(*) FROM ledger_entry WHERE reason = 'match_reward'`); n != 2*matches {
		t.Errorf("%d match_reward entries, want %d", n, 2*matches)
	}
	e.assertLedgerSound(t, "after the different-match loot race")
}

// TestConcurrentMixedTrafficOnOneHotPlayer: a purchase, a roll, a spend and a loot hammering one
// player at once never break the ledger; what the successful calls reported is what the balance
// holds. (The property test covers breadth; this is the single hottest row.)
func TestConcurrentMixedTrafficOnOneHotPlayer(t *testing.T) {
	e := newEcon(t)
	player := uuid.New()
	e.ticketsFor(t, player, 20)
	const n = 40
	var mu sync.Mutex
	model := map[string]int64{"coin": e.balance(t, player, "coin"), "ticket": e.balance(t, player, "ticket"), "shard": 0}
	record := func(entries []ledger.Entry) {
		mu.Lock()
		defer mu.Unlock()
		for _, en := range entries {
			if en.OwnerKind == "player" {
				model[en.Currency] += en.Delta
			}
		}
	}
	for i := 0; i < n; i++ {
		_ = e.db.ObserveMatch(e.ctx, store.MatchClaim{MatchID: uuid.MustParse(fmt.Sprintf("00000000-0000-4000-a000-%012x", i)), PlayerID: player, Source: "test"})
	}
	race(n, func(i int) {
		switch i % 4 {
		case 0:
			if r, err := e.ledger.Purchase(e.ctx, ledger.PurchaseRequest{PlayerID: player, OfferID: "ticket.one", Quantity: 1, Key: fmt.Sprintf("p-%d", i)}); err == nil {
				record(r.Entries)
			}
		case 1:
			if r, err := e.ledger.Roll(e.ctx, ledger.RollRequest{PlayerID: player, PoolID: "gem", Count: 1, Key: fmt.Sprintf("r-%d", i)}); err == nil {
				record(r.Entries)
			}
		case 2:
			if r, err := e.ledger.SpendDebit(e.ctx, ledger.SpendRequest{PlayerID: player, Key: fmt.Sprintf("s-%d", i), Reason: "test",
				Costs: []ledger.Cost{{Currency: "coin", Amount: 1000}}}); err == nil {
				record(r.Entries)
			}
		case 3:
			if r, err := e.loot(player, uuid.MustParse(fmt.Sprintf("00000000-0000-4000-a000-%012x", i))); err == nil {
				record(r.Entries)
			}
		}
	})
	for currency, want := range model {
		if got := e.balance(t, player, currency); got != want {
			t.Errorf("%s = %d, the successful calls reported %d", currency, got, want)
		}
	}
	e.assertLedgerSound(t, "after the hot-player race")
}
