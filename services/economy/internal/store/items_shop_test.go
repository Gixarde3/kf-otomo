package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// The documents these tests run under. They are written as the namespaces a deployment publishes,
// because that is the only way these rules arrive in production: a test that loaded them some other
// way would prove a path nothing uses.
const (
	testRulesDoc = `{
	  "currencies": ["coin", "ticket", "shard"],
	  "items": [
	    {"id": "item:1001", "stackable": false},
	    {"id": "item:1002", "stackable": false},
	    {"id": "skin:1", "stackable": false},
	    {"id": "skin:2", "stackable": false},
	    {"id": "fragment", "stackable": true, "max_stack": 5},
	    {"id": "copy:1001", "stackable": true, "max_stack": 99}
	  ],
	  "classes": {
	    "match.default": [{"currency": "coin", "amount": 100}],
	    "milestone.b": [{"currency": "coin", "amount": 500}, {"item": "item:1001", "amount": 1}],
	    "mission.small": [{"currency": "coin", "amount": 10}],
	    "mission.big": [{"currency": "coin", "amount": 40}],
	    "event.skin": [{"item": "skin:1", "amount": 1}],
    "event.copies": [{"item": "copy:1001", "amount": 3}]
	  },
	  "ceilings": [{"faucet": "*", "currency": "coin", "amount": 100000, "window": "24h"}]
	}`

	testShopDoc = `{
	  "offers": [
	    {"id": "ticket.single", "cost": [{"currency": "coin", "amount": 100}],
	     "grants": [{"currency": "ticket", "amount": 1}],
	     "limit": {"count": 3, "window": "168h"}, "window": {}},
	    {"id": "fragments.10", "cost": [{"currency": "coin", "amount": 20}],
	     "grants": [{"item": "fragment", "amount": 10}],
	     "limit": {"count": 0}, "window": {}},
	    {"id": "closed", "cost": [{"currency": "coin", "amount": 1}],
	     "grants": [{"currency": "ticket", "amount": 1}],
	     "limit": {"count": 0}, "window": {"end": "2020-01-01T00:00:00Z"}}
	  ]
	}`

	testGachaDoc = `{
	  "pools": [
	    {"id": "cosmetic", "cost": [{"currency": "ticket", "amount": 1}],
	     "entries": [
	       {"item": "skin:1", "weight": 1, "rarity": "common"},
	       {"item": "skin:2", "weight": 1, "rarity": "rare"}
	     ],
	     "pity": {"after": 2, "rarity": "rare"},
	     "duplicates": {"policy": "currency", "currency": "shard", "amount": 5},
	     "window": {}},
	    {"id": "stacking", "cost": [{"currency": "ticket", "amount": 1}],
	     "entries": [{"item": "fragment", "weight": 1, "rarity": "common"}],
	     "pity": {}, "duplicates": {"policy": "ignore"}, "window": {}}
	  ]
	}`

	testTasksDoc = `{
	  "tracks": [
	    {"id": "daily.win", "counter": "battle.win",
	     "term": {"kind": "daily", "reset_hour": 0},
	     "steps": [{"target": 1, "class": "mission.small"}, {"target": 3, "class": "mission.big"}]},
	    {"id": "lifetime.win", "counter": "battle.win",
	     "term": {"kind": "lifetime"},
	     "steps": [{"target": 2, "class": "mission.big"}]},
	    {"id": "chain.win", "counter": "battle.win",
	     "term": {"kind": "lifetime"}, "repeat": true,
	     "steps": [{"target": 1, "class": "mission.small"}, {"target": 2, "class": "mission.big"}]}
	  ]
	}`
)

// richFixture is one test's ledger over a truncated database, with the documents above loaded.
type richFixture struct {
	db     *store.DB
	ledger *store.Ledger
	ctx    context.Context
	set    *rules.Set
	now    time.Time
}

func newRich(t *testing.T) *richFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)

	docs := map[string][]byte{
		rules.NamespaceRules: []byte(testRulesDoc),
		rules.NamespaceShop:  []byte(testShopDoc),
		rules.NamespaceGacha: []byte(testGachaDoc),
		rules.NamespaceTasks: []byte(testTasksDoc),
	}
	set, err := rules.Load(docs, "42", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}

	clock := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	f := &richFixture{db: db, ctx: ctx, set: set, now: clock}
	f.ledger = store.NewLedger(db, func() *rules.Set { return set }, nil).
		WithClock(func() time.Time { return f.now })
	return f
}

// deterministicDraw makes every draw answer index n-1, so a test can point at one entry.
func (f *richFixture) alwaysDraw(pick func(total int64) int64) {
	f.ledger.WithDrawSource(pick)
}

func (f *richFixture) balance(t *testing.T, player uuid.UUID, currency string) int64 {
	t.Helper()
	var out int64
	err := f.db.Pool.QueryRow(f.ctx, `
		SELECT COALESCE(b.balance, 0)
		FROM ledger_account a LEFT JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid AND a.currency = $2`,
		player.String(), currency).Scan(&out)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatalf("read balance: %v", err)
	}
	return out
}

func (f *richFixture) itemQty(t *testing.T, player uuid.UUID, item string) int64 {
	t.Helper()
	var out int64
	err := f.db.Pool.QueryRow(f.ctx,
		`SELECT COALESCE(SUM(qty), 0) FROM inventory_item WHERE player_id = $1::uuid AND item_id = $2`,
		player.String(), item).Scan(&out)
	if err != nil {
		t.Fatalf("read item: %v", err)
	}
	return out
}

func (f *richFixture) grantClass(t *testing.T, player uuid.UUID, class, key string) (ledger.Result, error) {
	t.Helper()
	return f.ledger.Grant(f.ctx, ledger.GrantRequest{
		PlayerID: player, Key: key, Op: ledger.OpGrant, Reason: "test", Class: class,
	})
}

// seed pays the default class n times, which is how a test starts a player with money.
func (f *richFixture) seed(t *testing.T, player uuid.UUID, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := f.grantClass(t, player, "match.default", "seed-"+string(rune('a'+i))+"-"+player.String()[:8]); err != nil {
			t.Fatalf("seed grant %d: %v", i, err)
		}
	}
}

// TestGrantOfAPossessionIsADuplicate: a class that pays an item the player already has does not
// create a second row and does not fail — it reports a duplicate, and the money half still moves.
// That distinction matters to a game: "a milestone reached again" pays, and the item you already own is
// reported rather than silently swallowed.
func TestGrantOfAPossessionIsADuplicate(t *testing.T) {
	f := newRich(t)
	player := uuid.New()

	first, err := f.grantClass(t, player, "milestone.b", "rank-1")
	if err != nil {
		t.Fatalf("first grant: %v", err)
	}
	if len(first.Items) != 1 || first.Items[0].Item != "item:1001" || len(first.Duplicates) != 0 {
		t.Fatalf("first grant items = %+v duplicates = %+v, want one applied item", first.Items, first.Duplicates)
	}

	second, err := f.grantClass(t, player, "milestone.b", "rank-2")
	if err != nil {
		t.Fatalf("second grant: %v", err)
	}
	if len(second.Items) != 0 || len(second.Duplicates) != 1 || second.Duplicates[0].Item != "item:1001" {
		t.Fatalf("second grant items = %+v duplicates = %+v, want one duplicate", second.Items, second.Duplicates)
	}
	if got := f.itemQty(t, player, "item:1001"); got != 1 {
		t.Errorf("the item is held %d times, want 1", got)
	}
	if got := f.balance(t, player, "coin"); got != 1000 {
		t.Errorf("coin = %d, want 1000: both rank-ups pay, the item is what is refused", got)
	}
}

// TestStackOverflowRefusesTheWholeCall: a grant that would take a stack past its cap moves nothing
// at all — not the item, not the money — because a ten-pull or a reward is one call.
func TestStackOverflowRefusesTheWholeCall(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	f.seed(t, player, 1)

	// fragment caps at 5; the offer grants 10.
	_, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "fragments.10", Quantity: 1, Key: "overflow-1",
	})
	if !errors.Is(err, ledger.ErrStackOverflow) {
		t.Fatalf("purchase of an overflowing stack = %v, want ErrStackOverflow", err)
	}
	if got := f.itemQty(t, player, "fragment"); got != 0 {
		t.Errorf("fragments held = %d, want 0", got)
	}
	if got := f.balance(t, player, "coin"); got != 100 {
		t.Errorf("coin = %d, want the seeded 100 unchanged: the price must roll back with the refused grant", got)
	}
}

// TestItemJournalIsAppendOnly: the item journal is a journal, not a table with a history column.
func TestItemJournalIsAppendOnly(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.grantClass(t, player, "milestone.b", "journal-1"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	if _, err := f.db.Pool.Exec(f.ctx, `UPDATE inventory_event SET delta = 99`); err == nil {
		t.Error("an item event was updated")
	}
	if _, err := f.db.Pool.Exec(f.ctx, `DELETE FROM inventory_event`); err == nil {
		t.Error("an item event was deleted")
	}
}

// TestPurchaseIsIdempotentLimitedAndPaid: one call buys once, the same key buys nothing more, the
// limit is a rolling count, and the price comes from the shop rather than the caller.
func TestPurchaseIsIdempotentLimitedAndPaid(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	f.seed(t, player, 4)

	first, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "ticket.single", Quantity: 1, Key: "buy-1",
	})
	if err != nil {
		t.Fatalf("purchase: %v", err)
	}
	if got := f.balance(t, player, "coin"); got != 300 {
		t.Errorf("coin after one 100-coin purchase = %d, want 300", got)
	}
	if got := f.balance(t, player, "ticket"); got != 1 {
		t.Errorf("ticket = %d, want 1", got)
	}

	replay, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "ticket.single", Quantity: 1, Key: "buy-1",
	})
	if err != nil {
		t.Fatalf("replayed purchase: %v", err)
	}
	if !replay.Replayed {
		t.Error("the same key was not answered as a replay")
	}
	if got := f.balance(t, player, "coin"); got != 300 {
		t.Errorf("coin after a replay = %d, want 300", got)
	}
	if len(first.Entries) != len(replay.Entries) {
		t.Errorf("the replay answered %d entries, the original %d: a replay returns the stored body",
			len(replay.Entries), len(first.Entries))
	}

	// The limit is 3 per week; two more buys fit, a fourth does not.
	for _, key := range []string{"buy-2", "buy-3"} {
		if _, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
			PlayerID: player, OfferID: "ticket.single", Quantity: 1, Key: key,
		}); err != nil {
			t.Fatalf("purchase %s: %v", key, err)
		}
	}
	_, err = f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "ticket.single", Quantity: 1, Key: "buy-4",
	})
	if !errors.Is(err, ledger.ErrOfferLimitReached) {
		t.Fatalf("the fourth purchase = %v, want ErrOfferLimitReached", err)
	}
	if got := f.balance(t, player, "ticket"); got != 3 {
		t.Errorf("ticket = %d, want 3: the refused purchase must not have paid", got)
	}
}

// TestPurchaseRefusesWithoutFunds: a player who cannot pay is told so, and nothing moves.
func TestPurchaseRefusesWithoutFunds(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	_, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "ticket.single", Quantity: 1, Key: "poor-1",
	})
	if !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("purchase with an empty wallet = %v, want ErrInsufficientFunds", err)
	}
	if got := f.balance(t, player, "ticket"); got != 0 {
		t.Errorf("ticket = %d, want 0", got)
	}
	// The key was not burned: the same key may be used once the player can pay.
	if _, err := f.grantClass(t, player, "match.default", "seed"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "ticket.single", Quantity: 1, Key: "poor-1",
	}); err != nil {
		t.Errorf("the key from a refused purchase was burned: %v", err)
	}
}

// TestPurchaseRefusesAClosedOffer: a window is a window on the write path too, not only on the
// shelf the client reads.
func TestPurchaseRefusesAClosedOffer(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.grantClass(t, player, "match.default", "seed"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "closed", Quantity: 1, Key: "closed-1",
	})
	if !errors.Is(err, ledger.ErrOfferClosed) {
		t.Fatalf("purchase of a closed offer = %v, want ErrOfferClosed", err)
	}
}

// TestRollPaysThePriceAndDropsAnEntry: the pool decides what comes out; the price comes from the
// pool document, not from the caller, and the roll records the release it was made under.
func TestRollPaysThePriceAndDropsAnEntry(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.grantClass(t, player, "match.default", "seed-1"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := f.grantClass(t, player, "match.default", "seed-2"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "ticket.single", Quantity: 2, Key: "tickets",
	}); err != nil {
		t.Fatalf("buy tickets: %v", err)
	}

	// Every draw lands on the first entry (weight 1 of 2): skin:1.
	f.alwaysDraw(func(int64) int64 { return 0 })
	res, err := f.ledger.Roll(f.ctx, ledger.RollRequest{
		PlayerID: player, PoolID: "cosmetic", Count: 1, Key: "roll-1",
	})
	if err != nil {
		t.Fatalf("roll: %v", err)
	}
	if len(res.Draws) != 1 || res.Draws[0].Item != "skin:1" {
		t.Fatalf("draws = %+v, want skin:1", res.Draws)
	}
	if res.Release != "42" {
		t.Errorf("release = %q, want the release the rules came from", res.Release)
	}
	if got := f.balance(t, player, "ticket"); got != 1 {
		t.Errorf("ticket = %d, want 1 after paying one", got)
	}

	// The same key rolls nothing more.
	replay, err := f.ledger.Roll(f.ctx, ledger.RollRequest{
		PlayerID: player, PoolID: "cosmetic", Count: 1, Key: "roll-1",
	})
	if err != nil || !replay.Replayed {
		t.Fatalf("replayed roll = %+v, %v; want a replay", replay.Replayed, err)
	}
	if got := f.balance(t, player, "ticket"); got != 1 {
		t.Errorf("ticket after a replay = %d, want 1", got)
	}
}

// TestRollConvertsADuplicate: a second copy of a possession is worth what the pool says it is, and
// the credit lands in the same transaction as the roll.
func TestRollConvertsADuplicate(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	f.seed(t, player, 3)
	if _, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "ticket.single", Quantity: 2, Key: "tickets",
	}); err != nil {
		t.Fatalf("buy tickets: %v", err)
	}
	f.alwaysDraw(func(int64) int64 { return 0 })
	if _, err := f.ledger.Roll(f.ctx, ledger.RollRequest{
		PlayerID: player, PoolID: "cosmetic", Count: 1, Key: "roll-a",
	}); err != nil {
		t.Fatalf("first roll: %v", err)
	}
	res, err := f.ledger.Roll(f.ctx, ledger.RollRequest{
		PlayerID: player, PoolID: "cosmetic", Count: 1, Key: "roll-b",
	})
	if err != nil {
		t.Fatalf("second roll: %v", err)
	}
	if len(res.Draws) != 1 || !res.Draws[0].Duplicate {
		t.Fatalf("second draw = %+v, want a duplicate", res.Draws)
	}
	if res.Draws[0].PaidCurrency != "shard" || res.Draws[0].PaidAmount != 5 {
		t.Errorf("duplicate paid %s %d, want shard 5", res.Draws[0].PaidCurrency, res.Draws[0].PaidAmount)
	}
	if got := f.balance(t, player, "shard"); got != 5 {
		t.Errorf("shard = %d, want 5", got)
	}
}

// TestPityForcesTheRareRarity: after the pool's `after` consecutive misses, the draw is restricted
// to the pity rarity and says so, which is what makes a support answer about a run of bad luck
// possible.
func TestPityForcesTheRareRarity(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	f.seed(t, player, 4)
	if _, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
		PlayerID: player, OfferID: "ticket.single", Quantity: 3, Key: "tickets",
	}); err != nil {
		t.Fatalf("buy tickets: %v", err)
	}

	// Always the common entry. Pity is after 2 misses of "rare", so the third draw must be rare.
	f.alwaysDraw(func(int64) int64 { return 0 })
	for i, key := range []string{"pity-1", "pity-2", "pity-3"} {
		res, err := f.ledger.Roll(f.ctx, ledger.RollRequest{
			PlayerID: player, PoolID: "cosmetic", Count: 1, Key: key,
		})
		if err != nil {
			t.Fatalf("roll %s: %v", key, err)
		}
		if i < 2 && res.Draws[0].FromPity {
			t.Errorf("draw %d was forced by pity too early", i+1)
		}
		if i == 2 {
			if !res.Draws[0].FromPity {
				t.Errorf("the third draw was not forced by pity (%+v)", res.Draws[0])
			}
			if res.Draws[0].Item != "skin:2" {
				t.Errorf("the pity draw dropped %q, want the rare entry", res.Draws[0].Item)
			}
		}
		if res.Pity != int64(i+1)%3 && i < 2 {
			t.Errorf("pity counter after draw %d = %d", i+1, res.Pity)
		}
	}
}

// TestProgressCountsOnceAndClaimsOnce: a report is keyed, so a retried match-end counts once; a
// claim pays once, and a second claim with a *fresh* key is still refused, because the rung is
// already claimed.
func TestProgressCountsOnceAndClaimsOnce(t *testing.T) {
	f := newRich(t)
	player := uuid.New()

	report := ledger.ProgressRequest{PlayerID: player, Counter: "battle.win", Delta: 1, Key: "match-1:battle.win", Reason: "test"}
	if _, err := f.ledger.ReportProgress(f.ctx, report); err != nil {
		t.Fatalf("report: %v", err)
	}
	replay, err := f.ledger.ReportProgress(f.ctx, report)
	if err != nil || !replay.Replayed {
		t.Fatalf("replayed report = %v, %v; want a replay", replay.Replayed, err)
	}

	// battle.win advances three tracks: the daily ladder, the lifetime one and the chain.
	if len(replay.Tracks) != 3 {
		t.Fatalf("the report advanced %d tracks, want 3: %+v", len(replay.Tracks), replay.Tracks)
	}
	for _, tr := range replay.Tracks {
		if tr.Value != 1 {
			t.Errorf("%s value = %d, want 1: a replay must not count twice", tr.TrackID, tr.Value)
		}
	}

	claim, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "daily.win", Key: "claim-1"})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.Step != 0 || claim.Class != "mission.small" {
		t.Errorf("claim = step %d class %s, want step 0 mission.small", claim.Step, claim.Class)
	}
	if got := f.balance(t, player, "coin"); got != 10 {
		t.Errorf("coin = %d, want 10", got)
	}

	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "daily.win", Key: "claim-2"}); !errors.Is(err, ledger.ErrTrackNotClaimable) {
		t.Fatalf("a claim of an unreached rung = %v, want ErrTrackNotClaimable", err)
	}
	if got := f.balance(t, player, "coin"); got != 10 {
		t.Errorf("coin after the refused claim = %d, want 10", got)
	}
}

// TestRepeatTrackConsumesProgress: a repeating ladder costs the previous repetition's final target,
// so it cannot be claimed faster than it is earned. This is the property that stops a mission chain
// from becoming an infinite faucet.
func TestRepeatTrackConsumesProgress(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	// Two wins: enough for the first ladder (targets 1 and 2), and exactly enough for nothing more.
	if _, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{
		PlayerID: player, Counter: "battle.win", Delta: 2, Key: "match-1", Reason: "test",
	}); err != nil {
		t.Fatalf("report: %v", err)
	}
	for i, key := range []string{"c1", "c2"} {
		if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "chain.win", Key: key}); err != nil {
			t.Fatalf("claim %d: %v", i+1, err)
		}
	}
	// The ladder restarted at target 1, but a second repetition costs 2 more: 2 total is spent.
	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "chain.win", Key: "c3"}); !errors.Is(err, ledger.ErrTrackNotClaimable) {
		t.Fatalf("a claim of the next repetition with no new progress = %v, want ErrTrackNotClaimable", err)
	}

	if _, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{
		PlayerID: player, Counter: "battle.win", Delta: 2, Key: "match-2", Reason: "test",
	}); err != nil {
		t.Fatalf("second report: %v", err)
	}
	third, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "chain.win", Key: "c3"})
	if err != nil {
		t.Fatalf("claim after more progress: %v", err)
	}
	if third.Step != 0 {
		t.Errorf("the third claim took step %d, want step 0 of the second repetition", third.Step)
	}
}

// TestTasksReportsWhatIsClaimable: the player route's payload says, per track, what the counter is,
// which rungs are reached and which one claim would take.
func TestTasksReportsWhatIsClaimable(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{
		PlayerID: player, Counter: "battle.win", Delta: 1, Key: "m1", Reason: "test",
	}); err != nil {
		t.Fatalf("report: %v", err)
	}
	tracks, err := f.ledger.Tasks(f.ctx, player)
	if err != nil {
		t.Fatalf("Tasks: %v", err)
	}
	var daily *ledger.TrackState
	for i := range tracks {
		if tracks[i].TrackID == "daily.win" {
			daily = &tracks[i]
		}
	}
	if daily == nil {
		t.Fatalf("daily.win missing from %+v", tracks)
	}
	if daily.Value != 1 || len(daily.Steps) != 2 {
		t.Fatalf("daily = %+v, want value 1 and two steps", daily)
	}
	if !daily.Steps[0].Claimable || daily.Steps[0].Claimed {
		t.Errorf("step 0 = %+v, want claimable and unclaimed", daily.Steps[0])
	}
	if daily.Steps[1].Claimable {
		t.Errorf("step 1 is claimable at a counter of 1: %+v", daily.Steps[1])
	}
}

// TestDailyPeriodRollsOver: a day boundary empties the ladder without a job, because the period is
// computed from the clock.
func TestDailyPeriodRollsOver(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.ledger.ReportProgress(f.ctx, ledger.ProgressRequest{
		PlayerID: player, Counter: "battle.win", Delta: 3, Key: "m1", Reason: "test",
	}); err != nil {
		t.Fatalf("report: %v", err)
	}
	if _, err := f.ledger.Claim(f.ctx, ledger.ClaimRequest{PlayerID: player, TrackID: "daily.win", Key: "c1"}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	f.now = f.now.Add(24 * time.Hour)
	tracks, err := f.ledger.Tasks(f.ctx, player)
	if err != nil {
		t.Fatalf("Tasks: %v", err)
	}
	for _, tr := range tracks {
		if tr.TrackID != "daily.win" {
			continue
		}
		if tr.Value != 0 {
			t.Errorf("the daily counter is %d after midnight, want 0", tr.Value)
		}
		if tr.Steps[0].Claimed {
			t.Error("yesterday's claim is still claimed in today's period")
		}
	}
}

// TestConcurrentPurchasesRespectTheLimit: the limit is counted after the account lock, so a storm of
// buys of a limited offer lets exactly the limit through.
func TestConcurrentPurchasesRespectTheLimit(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	f.seed(t, player, 8)

	const callers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins, refusals := 0, 0
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{
				PlayerID: player, OfferID: "ticket.single", Quantity: 1, Key: "storm-" + string(rune('a'+i)),
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ledger.ErrOfferLimitReached), errors.Is(err, ledger.ErrInsufficientFunds):
				refusals++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if wins != 3 {
		t.Errorf("%d purchases succeeded, want exactly the limit of 3", wins)
	}
	if got := f.balance(t, player, "ticket"); got != 3 {
		t.Errorf("ticket = %d, want 3", got)
	}
}

// TestGrantResultIsStableJSON: the stored replay body round-trips, which is what makes a replay
// answer the original call rather than a recomputation.
func TestGrantResultIsStableJSON(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	res, err := f.grantClass(t, player, "milestone.b", "stable-1")
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back ledger.Result
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(back.Items) != 1 || back.Items[0].Item != res.Items[0].Item || back.Balances[0] != res.Balances[0] {
		t.Errorf("round trip = %+v, want %+v", back, res)
	}
}
