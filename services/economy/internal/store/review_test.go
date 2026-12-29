package store_test

// Review tests (2026-10-28). Each one pins a specific question from the review brief. A test
// whose name ends in "Bug" asserts the behaviour the README promises and fails on the branch as
// it stands; the others pin current behaviour that the review reports as a design question.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

const reviewRules = `{
  "currencies": ["coin", "ticket", "shard"],
  "items": [
    {"id": "skin:1", "stackable": false},
    {"id": "skin:2", "stackable": false},
    {"id": "skin:3", "stackable": false},
    {"id": "frag", "stackable": true}
  ],
  "classes": {
    "a": [{"currency": "coin", "amount": 100}],
    "b": [{"currency": "coin", "amount": 100}],
    "coins": [{"currency": "coin", "amount": 1000}],
    "tickets": [{"currency": "ticket", "amount": 10}],
    "mission.small": [{"currency": "coin", "amount": 10}],
    "mission.big": [{"currency": "coin", "amount": 40}],
    "own.1": [{"item": "skin:1", "amount": 1}],
    "own.2": [{"item": "skin:2", "amount": 1}],
    "frag.one": [{"item": "frag", "amount": 1}]
  },
  "ceilings": [{"faucet": "*", "currency": "coin", "amount": 150, "window": "24h"},
               {"faucet": "coins", "currency": "coin", "amount": 1000000, "window": "24h"}]
}`

// reviewLedger loads docs over the rules above (docs may override economy.rules) and returns a
// ledger with a settable clock.
func reviewLedger(t *testing.T, db *store.DB, docs map[string]string, now *time.Time) *store.Ledger {
	t.Helper()
	raw := map[string][]byte{rules.NamespaceRules: []byte(reviewRules)}
	for k, v := range docs {
		raw[k] = []byte(v)
	}
	set, err := rules.Load(raw, "r", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	l := store.NewLedger(db, func() *rules.Set { return set }, nil)
	if now != nil {
		l = l.WithClock(func() time.Time { return *now })
	}
	return l
}

func reviewDB(t *testing.T) (*store.DB, context.Context) {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	return db, ctx
}

func grantOf(ctx context.Context, l *store.Ledger, player uuid.UUID, class, key string, _ bool) (ledger.Result, error) {
	return l.Grant(ctx, ledger.GrantRequest{PlayerID: player, Key: key, Op: ledger.OpGrant, Reason: "review", Class: class})
}

func balanceOf(t *testing.T, db *store.DB, ctx context.Context, player uuid.UUID, currency string) int64 {
	t.Helper()
	var out int64
	err := db.Pool.QueryRow(ctx, `
		SELECT COALESCE(b.balance, 0) FROM ledger_account a LEFT JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid AND a.currency = $2`, player.String(), currency).Scan(&out)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	return out
}

func count(t *testing.T, db *store.DB, ctx context.Context, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// Q1/Q8: the wildcard ceiling is a per-class default, not a shared budget. budgetUsed filters by
// the *class* name even when the ceiling that applies is "*", so every class matching the wildcard
// gets its own full allowance.
func TestReviewWildcardCeilingIsOneAllowance(t *testing.T) {
	db, ctx := reviewDB(t)
	l := reviewLedger(t, db, nil, nil)
	p := uuid.New()
	// The wildcard is the player's allowance in coin, whatever class paid it: 150/24h.
	if _, err := grantOf(ctx, l, p, "a", "k1", false); err != nil {
		t.Fatalf("first 100: %v", err)
	}
	if _, err := grantOf(ctx, l, p, "b", "k2", false); !errors.Is(err, ledger.ErrBudgetExceeded) {
		t.Fatalf("a second class paying another 100 = %v, want ErrBudgetExceeded: a wildcard ceiling is one allowance, not one per class", err)
	}
	if got := balanceOf(t, db, ctx, p, "coin"); got != 100 {
		t.Errorf("coin = %d, want 100", got)
	}
	// A class with a generous ceiling of its own is still bound by the wildcard: two promises, and
	// the stricter one wins.
	if _, err := grantOf(ctx, l, p, "coins", "k3", false); !errors.Is(err, ledger.ErrBudgetExceeded) {
		t.Errorf("a class with its own high ceiling = %v, want ErrBudgetExceeded: the wildcard binds too", err)
	}
}

// Q1: the ceiling cannot be bypassed. The request used to carry a NoCeiling flag that Grant passed
// straight through, so any in-process caller could pay past the cap; the flag is gone and every
// payout is checked. This test is the control: the same grant refused twice, with nothing a caller
// can set to change it.
func TestReviewGrantCannotBypassTheCeiling(t *testing.T) {
	db, ctx := reviewDB(t)
	l := reviewLedger(t, db, nil, nil)
	p := uuid.New()
	if _, err := grantOf(ctx, l, p, "a", "k1", false); err != nil {
		t.Fatalf("first grant: %v", err)
	}
	if _, err := grantOf(ctx, l, p, "a", "k2", false); !errors.Is(err, ledger.ErrBudgetExceeded) {
		t.Fatalf("second grant = %v, want ErrBudgetExceeded", err)
	}
	if got := balanceOf(t, db, ctx, p, "coin"); got != 100 {
		t.Errorf("coin = %d, want 100: the ceiling holds", got)
	}
}

// Q8: a shop document can mint a capped currency with no ceiling at all, including the currency it
// is priced in. economy.rules caps coin at 150/24h for every class; the offer below turns 1 coin
// into 1,000,000 and Load accepts it.
func TestReviewShopOfferMayNotMintItsOwnCost(t *testing.T) {
	// The offer turns 1 coin into 1,000,000 coin. It used to load and pay; a published document is
	// the one way around a ceiling that no runtime caller has, so it is refused at load instead.
	_, err := rules.Load(map[string][]byte{
		rules.NamespaceRules: []byte(reviewRules),
		rules.NamespaceShop: []byte(`{"offers": [{
			"id": "mint",
			"cost": [{"currency": "coin", "amount": 1}],
			"grants": [{"currency": "coin", "amount": 1000000}],
			"limit": {"count": 0}, "window": {}
		}]}`),
	}, "r", "config")
	if err == nil {
		t.Fatal("an offer that grants the currency it costs was accepted")
	}
	if !strings.Contains(err.Error(), "may not pay out the currency it costs") {
		t.Errorf("error = %v, want it to name the rule", err)
	}
}

// Q2: eight concurrent claims of the same rung under eight different keys pay exactly once.
func TestReviewConcurrentClaimsPayOneRung(t *testing.T) {
	db, ctx := reviewDB(t)
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	l := reviewLedger(t, db, map[string]string{rules.NamespaceTasks: `{"tracks": [
	  {"id": "d", "counter": "win", "term": {"kind": "daily"}, "steps": [{"target": 1, "class": "mission.small"}]}]}`}, &now)
	p := uuid.New()
	if _, err := l.ReportProgress(ctx, ledger.ProgressRequest{PlayerID: p, Counter: "win", Delta: 1, Key: "m1", Reason: "t"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins, refused := 0, 0
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := l.Claim(ctx, ledger.ClaimRequest{PlayerID: p, TrackID: "d", Key: fmt.Sprintf("c%d", i)})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ledger.ErrTrackNotClaimable):
				refused++
			default:
				t.Errorf("claim %d: %v", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	t.Logf("wins=%d refused=%d coin=%d claim rows=%d", wins, refused, balanceOf(t, db, ctx, p, "coin"),
		count(t, db, ctx, `SELECT count(*) FROM progress_claim WHERE player_id = $1::uuid`, p.String()))
	if wins != 1 || balanceOf(t, db, ctx, p, "coin") != 10 {
		t.Errorf("one rung paid %d times (coin %d)", wins, balanceOf(t, db, ctx, p, "coin"))
	}
}

// Q2: a claim whose grant is refused (here by the ceiling) writes no claim row and leaves the rung
// the next claimable one.
func TestReviewClaimRefusedByBudgetLeavesRungClaimable(t *testing.T) {
	db, ctx := reviewDB(t)
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	l := reviewLedger(t, db, map[string]string{rules.NamespaceTasks: `{"tracks": [
	  {"id": "d", "counter": "win", "term": {"kind": "daily"}, "steps": [{"target": 1, "class": "a"}]}]}`}, &now)
	p := uuid.New()
	if _, err := grantOf(ctx, l, p, "a", "g1", false); err != nil { // 100 of the 150 the wildcard allows class a
		t.Fatal(err)
	}
	if _, err := l.ReportProgress(ctx, ledger.ProgressRequest{PlayerID: p, Counter: "win", Delta: 1, Key: "m1", Reason: "t"}); err != nil {
		t.Fatal(err)
	}
	_, err := l.Claim(ctx, ledger.ClaimRequest{PlayerID: p, TrackID: "d", Key: "c1"})
	if !errors.Is(err, ledger.ErrBudgetExceeded) {
		t.Fatalf("claim = %v, want budget_exceeded", err)
	}
	rows := count(t, db, ctx, `SELECT count(*) FROM progress_claim WHERE player_id = $1::uuid`, p.String())
	keys := count(t, db, ctx, `SELECT count(*) FROM idempotency WHERE player_id = $1::uuid AND key = 'c1'`, p.String())
	tasks, err := l.Tasks(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after refused claim: claim rows=%d, key c1 rows=%d, step0 claimable=%t", rows, keys, tasks[0].Steps[0].Claimable)
	if rows != 0 || keys != 0 || !tasks[0].Steps[0].Claimable {
		t.Error("a refused claim left state behind")
	}
}

// Q3: a ten-pull that lands on the same unowned possession ten times grants it once and converts
// the other nine, once each.
func TestReviewTenPullOfOneItem(t *testing.T) {
	db, ctx := reviewDB(t)
	l := reviewLedger(t, db, map[string]string{rules.NamespaceGacha: `{"pools": [
	  {"id": "one", "cost": [{"currency": "ticket", "amount": 1}],
	   "entries": [{"item": "skin:1", "weight": 1, "rarity": "c"}],
	   "duplicates": {"policy": "currency", "currency": "shard", "amount": 5}, "window": {}}]}`}, nil)
	p := uuid.New()
	if _, err := grantOf(ctx, l, p, "tickets", "t", false); err != nil {
		t.Fatal(err)
	}
	res, err := l.Roll(ctx, ledger.RollRequest{PlayerID: p, PoolID: "one", Count: 10, Key: "r"})
	if err != nil {
		t.Fatalf("roll: %v", err)
	}
	dups := 0
	for _, d := range res.Draws {
		if d.Duplicate {
			dups++
		}
	}
	events := count(t, db, ctx, `SELECT count(*) FROM inventory_event WHERE player_id = $1::uuid`, p.String())
	t.Logf("draws=%d duplicates=%d items=%v shard=%d skin:1 events=%d", len(res.Draws), dups, res.Items, balanceOf(t, db, ctx, p, "shard"), events)
	if dups != 9 || balanceOf(t, db, ctx, p, "shard") != 45 || events != 1 {
		t.Error("a draw was granted and converted, or converted twice")
	}
}

// Q3: reroll with every entry owned: nothing granted, nothing converted, the price is still paid,
// and the loop terminates.
func TestReviewRerollWithEverythingOwned(t *testing.T) {
	db, ctx := reviewDB(t)
	l := reviewLedger(t, db, map[string]string{rules.NamespaceGacha: `{"pools": [
	  {"id": "rr", "cost": [{"currency": "ticket", "amount": 1}],
	   "entries": [{"item": "skin:1", "weight": 1, "rarity": "c"}, {"item": "skin:2", "weight": 1, "rarity": "r"}],
	   "duplicates": {"policy": "reroll"}, "window": {}}]}`}, nil)
	p := uuid.New()
	for _, c := range []string{"tickets", "own.1", "own.2"} {
		if _, err := grantOf(ctx, l, p, c, c, false); err != nil {
			t.Fatal(err)
		}
	}
	res, err := l.Roll(ctx, ledger.RollRequest{PlayerID: p, PoolID: "rr", Count: 10, Key: "r"})
	if err != nil {
		t.Fatalf("roll: %v", err)
	}
	dups := 0
	for _, d := range res.Draws {
		if d.Duplicate && d.PaidAmount == 0 {
			dups++
		}
	}
	t.Logf("draws=%d unpaid duplicates=%d items=%v ticket=%d shard=%d", len(res.Draws), dups, res.Items,
		balanceOf(t, db, ctx, p, "ticket"), balanceOf(t, db, ctx, p, "shard"))
	if dups != 10 || len(res.Items) != 0 || balanceOf(t, db, ctx, p, "ticket") != 0 {
		t.Error("an all-owned reroll pool granted or converted something")
	}
}

// Q3 (side effect): a pity-forced draw that is a duplicate under "reroll" is replaced by a draw
// from the whole pool; the result no longer says it came from pity and the counter keeps climbing.
func TestReviewRerollDropsThePityMark(t *testing.T) {
	db, ctx := reviewDB(t)
	l := reviewLedger(t, db, map[string]string{rules.NamespaceGacha: `{"pools": [
	  {"id": "rp", "cost": [{"currency": "ticket", "amount": 1}],
	   "entries": [{"item": "skin:1", "weight": 1, "rarity": "c"}, {"item": "skin:2", "weight": 1, "rarity": "r"},
	               {"item": "skin:3", "weight": 1, "rarity": "c"}],
	   "pity": {"after": 1, "rarity": "r"}, "duplicates": {"policy": "reroll"}, "window": {}}]}`}, nil)
	p := uuid.New()
	for _, c := range []string{"tickets", "own.2"} {
		if _, err := grantOf(ctx, l, p, c, c, false); err != nil {
			t.Fatal(err)
		}
	}
	// draw 1: total 3, idx 0 -> skin:1 (miss). draw 2: forced, rare-only total 1 -> skin:2 (owned)
	// -> reroll total 3, idx 2 -> skin:3.
	seq := []int64{0, 0, 2}
	i := 0
	l.WithDrawSource(func(int64) int64 { v := seq[i%len(seq)]; i++; return v })
	res, err := l.Roll(ctx, ledger.RollRequest{PlayerID: p, PoolID: "rp", Count: 2, Key: "r"})
	if err != nil {
		t.Fatalf("roll: %v", err)
	}
	if len(res.Draws) != 2 {
		t.Fatalf("draws = %d, want 2", len(res.Draws))
	}
	second := res.Draws[1]
	if !second.FromPity {
		t.Errorf("the pity draw lost its mark: %+v", second)
	}
	if second.Item != "skin:2" {
		t.Errorf("the pity draw answered %q, want the rare entry even though it is owned: a reroll must not replace a pity draw", second.Item)
	}
	if res.Pity != 0 {
		t.Errorf("pity after a forced draw = %d, want 0", res.Pity)
	}
}

// Q4: the limit is exact only while two purchases of one offer share a balance-row lock. A release
// that changes the offer's price currency while purchases are in flight breaks that: the purchase
// under the old release locks coin, the one under the new release locks ticket, both count zero
// prior purchases, and both commit. The external lock on the item row only holds them both past
// the limit check so the interleaving is deterministic.
func TestReviewPurchaseLimitAcrossARepricingReleaseBug(t *testing.T) {
	db, ctx := reviewDB(t)
	offer := func(currency string, amount int) string {
		return fmt.Sprintf(`{"offers": [{"id": "lim", "cost": [{"currency": %q, "amount": %d}],
		  "grants": [{"item": "frag", "amount": 1}], "limit": {"count": 1, "window": "168h"}, "window": {}}]}`, currency, amount)
	}
	run := func(t *testing.T, lA, lB *store.Ledger) (okA, okB error, rows int) {
		p := uuid.New()
		for _, c := range []string{"a", "tickets", "frag.one"} {
			if _, err := grantOf(ctx, lA, p, c, c, false); err != nil {
				t.Fatal(err)
			}
		}
		hold, err := db.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hold.Exec(ctx, `SELECT 1 FROM inventory_item WHERE player_id = $1::uuid AND item_id = 'frag' FOR UPDATE`, p.String()); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, okA = lA.Purchase(ctx, ledger.PurchaseRequest{PlayerID: p, OfferID: "lim", Quantity: 1, Key: "pa"})
		}()
		go func() {
			defer wg.Done()
			_, okB = lB.Purchase(ctx, ledger.PurchaseRequest{PlayerID: p, OfferID: "lim", Quantity: 1, Key: "pb"})
		}()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if count(t, db, ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) >= 2 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = hold.Rollback(ctx)
		wg.Wait()
		rows = count(t, db, ctx, `SELECT count(*) FROM offer_purchase WHERE player_id = $1::uuid AND offer_id = 'lim'`, p.String())
		return okA, okB, rows
	}

	coin := reviewLedger(t, db, map[string]string{rules.NamespaceShop: offer("coin", 10)}, nil)
	ticket := reviewLedger(t, db, map[string]string{rules.NamespaceShop: offer("ticket", 1)}, nil)

	a, b, rows := run(t, coin, coin)
	t.Logf("control, one release: A=%v B=%v purchase rows=%d", a, b, rows)
	if rows != 1 {
		t.Errorf("control: %d purchases of a limit-1 offer", rows)
	}
	a, b, rows = run(t, coin, ticket)
	t.Logf("repriced mid-flight: A=%v B=%v purchase rows=%d", a, b, rows)
	if rows > 1 {
		t.Errorf("limit 1 per 168h, %d purchases committed", rows)
	}
}

// Q9: two daily tracks on one counter with different reset hours write the same period key, so
// each sees wins from outside its own day.
func TestReviewDailyResetHoursShareACounterBug(t *testing.T) {
	db, ctx := reviewDB(t)
	now := time.Date(2026, 10, 28, 2, 0, 0, 0, time.UTC)
	l := reviewLedger(t, db, map[string]string{rules.NamespaceTasks: `{"tracks": [
	  {"id": "midnight", "counter": "win", "term": {"kind": "daily", "reset_hour": 0}, "steps": [{"target": 2, "class": "mission.small"}]},
	  {"id": "four", "counter": "win", "term": {"kind": "daily", "reset_hour": 4}, "steps": [{"target": 2, "class": "mission.small"}]}]}`}, &now)
	p := uuid.New()
	if _, err := l.ReportProgress(ctx, ledger.ProgressRequest{PlayerID: p, Counter: "win", Delta: 1, Key: "w1", Reason: "t"}); err != nil {
		t.Fatal(err)
	}
	now = time.Date(2026, 10, 28, 5, 0, 0, 0, time.UTC)
	if _, err := l.ReportProgress(ctx, ledger.ProgressRequest{PlayerID: p, Counter: "win", Delta: 1, Key: "w2", Reason: "t"}); err != nil {
		t.Fatal(err)
	}
	tasks, err := l.Tasks(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range tasks {
		t.Logf("track %s period %s value %d claimable %t", tr.TrackID, tr.Period, tr.Value, tr.Steps[0].Claimable)
		if tr.TrackID == "four" && tr.Value != 1 {
			t.Errorf("track 'four' (resets 04:00) counts %d wins since 04:00 on 10-28; one was won at 05:00, the other at 02:00 belongs to 10-27's day", tr.Value)
		}
	}
	if _, err := l.Claim(ctx, ledger.ClaimRequest{PlayerID: p, TrackID: "four", Key: "c"}); err == nil {
		t.Errorf("track 'four' paid its 2-win rung after 1 win in its day")
	}
}

// Q9: a repeating ladder whose steps are republished wedges: claim rows are keyed by
// (repetition, step) derived from the *count* of claims, so a new step count maps the next claim
// onto a row an old claim already holds, and every later claim is refused for ever.
func TestReviewRepublishedRepeatLadderWedgesBug(t *testing.T) {
	db, ctx := reviewDB(t)
	before := reviewLedger(t, db, map[string]string{rules.NamespaceTasks: `{"tracks": [
	  {"id": "chain", "counter": "win", "term": {"kind": "lifetime"}, "repeat": true, "steps": [{"target": 10, "class": "mission.small"}]}]}`}, nil)
	after := reviewLedger(t, db, map[string]string{rules.NamespaceTasks: `{"tracks": [
	  {"id": "chain", "counter": "win", "term": {"kind": "lifetime"}, "repeat": true,
	   "steps": [{"target": 5, "class": "mission.small"}, {"target": 10, "class": "mission.big"}]}]}`}, nil)
	p := uuid.New()
	if _, err := before.ReportProgress(ctx, ledger.ProgressRequest{PlayerID: p, Counter: "win", Delta: 50, Key: "w1", Reason: "t"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := before.Claim(ctx, ledger.ClaimRequest{PlayerID: p, TrackID: "chain", Key: fmt.Sprintf("b%d", i)}); err != nil {
			t.Fatalf("claim %d before: %v", i, err)
		}
	}
	if _, err := after.ReportProgress(ctx, ledger.ProgressRequest{PlayerID: p, Counter: "win", Delta: 100, Key: "w2", Reason: "t"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		_, err := after.Claim(ctx, ledger.ClaimRequest{PlayerID: p, TrackID: "chain", Key: fmt.Sprintf("a%d", i)})
		t.Logf("claim %d after republish (counter 150): err=%v", i, err)
		if err != nil {
			t.Errorf("claim %d after republish refused with 150 progress: %v", i, err)
		}
	}
}

// Q10: OpConsume is "consume", and migration 00002's CHECK does not list it, so every Consume fails
// at the idempotency insert.
func TestReviewConsumeIsRefusedBySchemaBug(t *testing.T) {
	db, ctx := reviewDB(t)
	l := reviewLedger(t, db, nil, nil)
	p := uuid.New()
	if _, err := grantOf(ctx, l, p, "frag.one", "f", false); err != nil {
		t.Fatal(err)
	}
	_, err := l.Consume(ctx, ledger.ConsumeRequest{PlayerID: p, ItemID: "frag", Qty: 1, Key: "use", Reason: "craft"})
	if err != nil {
		t.Errorf("Consume of an item the player holds: %v", err)
	}
}

// Q10: 00002's Down re-adds the three-op CHECK before it drops anything, so it fails on any
// database that has served a purchase, roll, claim or progress report. Runs in its own database.
func TestReviewDownMigrationAfterUseBug(t *testing.T) {
	base := testdb.URL(t)
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "economy_review_down"
	_, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + name)
	if _, err := admin.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`) }()
	u.Path = "/" + name
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := testdb.Goose().Up(db, "."); err != nil {
		t.Fatalf("up: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO idempotency (player_id, key, op) VALUES ($1::uuid, 'k', 'purchase')`, uuid.New().String()); err != nil {
		t.Fatal(err)
	}
	if err := testdb.Goose().DownTo(db, ".", 1); err != nil {
		t.Errorf("down to 00001 after one purchase: %v", strings.SplitN(err.Error(), "\n", 2)[0])
	}
}
