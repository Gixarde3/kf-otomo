package store_test

// A bundle's own price, over Postgres: an eleven-pull that costs ten.

import (
	"context"
	"errors"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

const bundlePriceRules = `{
  "currencies": ["coin"],
  "items": [{"id": "card:1", "stackable": true}],
  "classes": {"coins": [{"currency": "coin", "amount": 3000}]}
}`

const bundlePricePools = `{"pools": [
  {"id": "priced", "cost": [{"currency": "coin", "amount": 300}],
   "bundle": {"count": 11, "cost": [{"currency": "coin", "amount": 3000}]},
   "entries": [{"item": "card:1", "weight": 1}], "duplicates": {"policy": "ignore"}, "window": {}},
  {"id": "scaled", "cost": [{"currency": "coin", "amount": 300}], "bundle": {"count": 11},
   "entries": [{"item": "card:1", "weight": 1}], "duplicates": {"policy": "ignore"}, "window": {}}
]}`

func newBundlePriceLedger(t *testing.T) (*store.Ledger, *store.DB, context.Context, uuid.UUID) {
	t.Helper()
	db, ctx := reviewDB(t)
	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules: []byte(bundlePriceRules),
		rules.NamespaceGacha: []byte(bundlePricePools),
	}, "r", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	l := store.NewLedger(db, func() *rules.Set { return set }, nil).WithClock(func() time.Time { return now })
	p := uuid.New()
	if _, err := grantOf(ctx, l, p, "coins", "g1", false); err != nil {
		t.Fatalf("grant: %v", err)
	}
	return l, db, ctx, p
}

// TestBundleCostIsChargedOnceForTheWholeBundle: 3000 coins buy the declared eleven-pull of a pool
// whose single draw costs 300, and nothing is left.
func TestBundleCostIsChargedOnceForTheWholeBundle(t *testing.T) {
	l, db, ctx, p := newBundlePriceLedger(t)
	res, err := l.Roll(ctx, ledger.RollRequest{PlayerID: p, PoolID: "priced", Count: 11, Key: "r1"})
	if err != nil {
		t.Fatalf("roll: %v", err)
	}
	if len(res.Draws) != 11 {
		t.Errorf("draws = %d, want 11", len(res.Draws))
	}
	if got := balanceOf(t, db, ctx, p, "coin"); got != 0 {
		t.Errorf("coin = %d after the bundle, want 3000 - 3000 = 0", got)
	}
}

// TestBundleWithoutCostStillCostsCountDraws: a bundle that names no price is the pool's cost times
// its count, exactly as before, so 3000 coins do not buy eleven draws at 300.
func TestBundleWithoutCostStillCostsCountDraws(t *testing.T) {
	l, db, ctx, p := newBundlePriceLedger(t)
	_, err := l.Roll(ctx, ledger.RollRequest{PlayerID: p, PoolID: "scaled", Count: 11, Key: "r1"})
	if !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("err = %v, want ErrInsufficientFunds (11 x 300 = 3300 > 3000)", err)
	}
	if got := balanceOf(t, db, ctx, p, "coin"); got != 3000 {
		t.Errorf("coin = %d after a refusal, want 3000", got)
	}
}

// TestBundlePriceAppliesOnlyToTheBundle: a smaller count on the priced pool is single draws at the
// pool's cost.
func TestBundlePriceAppliesOnlyToTheBundle(t *testing.T) {
	l, db, ctx, p := newBundlePriceLedger(t)
	if _, err := l.Roll(ctx, ledger.RollRequest{PlayerID: p, PoolID: "priced", Count: 2, Key: "r1"}); err != nil {
		t.Fatalf("roll: %v", err)
	}
	if got := balanceOf(t, db, ctx, p, "coin"); got != 2400 {
		t.Errorf("coin = %d after two single draws, want 3000 - 2*300 = 2400", got)
	}
}
