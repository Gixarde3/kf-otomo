package store_test

// An offer that is an experiment's variant point, over Postgres: the purchase charges the price of
// the buyer's variant, resolved from the assignment on the server (design/37 §10.3).

import (
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/experiment"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

const variantPriceRules = `{
  "currencies": ["coin", "gem"],
  "classes": {"coins": [{"currency": "coin", "amount": 1000}]}
}`

const variantPriceShop = `{"offers": [
  {"id": "gems", "cost": [{"currency": "coin", "amount": 100}], "grants": [{"currency": "gem", "amount": 10}],
   "$experiment": "price_test", "$variants": {"cheap": {"cost": [{"currency": "coin", "amount": 80}]}}}
]}`

const variantPriceExperiments = `{"experiments": [{
  "id": "price_test", "salt": "price-test-salt",
  "variants": [{"id": "control", "weight": 5000}, {"id": "cheap", "weight": 5000}],
  "starts_at": "2026-12-01T00:00:00Z", "ends_at": "2026-12-29T00:00:00Z",
  "metrics": ["economy_spend"],
  "minimum_detectable_effect": {"metric": "economy_spend", "baseline": 10, "standard_deviation": 5, "absolute": 1}
}]}`

func TestPurchaseChargesTheBuyersVariantPrice(t *testing.T) {
	db, ctx := reviewDB(t)
	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules:       []byte(variantPriceRules),
		rules.NamespaceShop:        []byte(variantPriceShop),
		rules.NamespaceExperiments: []byte(variantPriceExperiments),
	}, "r", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	l := store.NewLedger(db, func() *rules.Set { return set }, nil).WithClock(func() time.Time { return now })

	def := experiment.Definition{Salt: "price-test-salt", Variants: []experiment.Variant{{ID: "control", Weight: 5000}, {ID: "cheap", Weight: 5000}}}
	found := map[string]uuid.UUID{}
	for len(found) < 2 {
		p := uuid.New()
		v := experiment.Assign(def, p.String())
		if _, ok := found[v]; !ok {
			found[v] = p
		}
	}
	for variant, want := range map[string]int64{"cheap": 920, "control": 900} {
		p := found[variant]
		if _, err := grantOf(ctx, l, p, "coins", "seed", false); err != nil {
			t.Fatalf("grant: %v", err)
		}
		if _, err := l.Purchase(ctx, ledger.PurchaseRequest{PlayerID: p, OfferID: "gems", Quantity: 1, Key: "buy"}); err != nil {
			t.Fatalf("%s purchase: %v", variant, err)
		}
		if got := balanceOf(t, db, ctx, p, "coin"); got != want {
			t.Errorf("%s player has %d coin after the purchase, want %d", variant, got, want)
		}
		if got := balanceOf(t, db, ctx, p, "gem"); got != 10 {
			t.Errorf("%s player has %d gem, want 10", variant, got)
		}
	}
}
