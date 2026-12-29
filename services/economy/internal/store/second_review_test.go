package store_test

import (
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// loadDocs is rules.Load with the release the tests use.
func loadDocs(docs map[string][]byte) (*rules.Set, error) {
	return rules.Load(docs, "r", "config")
}

// The two properties the second review found broken in the first round of fixes, kept as
// regression tests: a capped duplicate must not buy a free reroll, and a currency loop across two
// documents must be refused at load.

// TestCappedDuplicateDoesNotRefundThePull: when the duplicate conversion is refused by the ceiling,
// the roll still commits, the draw is reported unpaid, and the price stays paid. Anything else hands a
// player near their cap an unlimited reroll.
func TestCappedDuplicateDoesNotRefundThePull(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	// Tighten the shard ceiling so the conversion is refused: 1 shard allowed, 15 paid.
	set, err := loadDocs(map[string][]byte{
		"economy.rules": []byte(`{
		  "currencies": ["coin", "ticket", "shard"],
		  "items": [{"id": "skin:1", "stackable": false}, {"id": "skin:2", "stackable": false}],
		  "classes": {"seed": [{"currency": "ticket", "amount": 3}]},
		  "ceilings": [{"faucet": "*", "currency": "shard", "amount": 1, "window": "24h"}]
		}`),
		"economy.gacha": []byte(`{"pools": [{"id": "p", "cost": [{"currency": "ticket", "amount": 1}],
		  "entries": [{"item": "skin:1", "weight": 1, "rarity": "c"}],
		  "pity": {}, "duplicates": {"policy": "currency", "currency": "shard", "amount": 15}, "window": {}}]}`),
	})
	if err != nil {
		t.Fatalf("rules: %v", err)
	}
	f.ledger = store.NewLedger(f.db, func() *rules.Set { return set }, nil).
		WithClock(func() time.Time { return f.now })

	if _, err := f.grantClass(t, player, "seed", "seed-tickets"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	f.alwaysDraw(func(int64) int64 { return 0 })
	if _, err := f.ledger.Roll(f.ctx, ledger.RollRequest{PlayerID: player, PoolID: "p", Count: 1, Key: "r1"}); err != nil {
		t.Fatalf("first roll: %v", err)
	}

	res, err := f.ledger.Roll(f.ctx, ledger.RollRequest{PlayerID: player, PoolID: "p", Count: 1, Key: "r2"})
	if err != nil {
		t.Fatalf("second roll = %v, want it to commit with an unpaid duplicate", err)
	}
	if len(res.Draws) != 1 || !res.Draws[0].Duplicate {
		t.Fatalf("draws = %+v, want one duplicate", res.Draws)
	}
	if res.Draws[0].PaidAmount != 0 {
		t.Errorf("the capped duplicate paid %d, want 0", res.Draws[0].PaidAmount)
	}
	if got := f.balance(t, player, "ticket"); got != 1 {
		t.Errorf("ticket = %d, want 1: both pulls were paid for", got)
	}
	if got := f.balance(t, player, "shard"); got != 0 {
		t.Errorf("shard = %d, want 0: the conversion was refused", got)
	}
}

// TestCurrencyLoopAcrossDocumentsIsRefused: coin buys a ticket and the ticket buys coin is a mint with
// a click in the middle, even though neither offer mints on its own.
func TestCurrencyLoopAcrossDocumentsIsRefused(t *testing.T) {
	_, err := loadDocs(map[string][]byte{
		"economy.rules": []byte(`{"currencies":["coin","ticket"],
		  "classes":{"seed":[{"currency":"coin","amount":1}]},"ceilings":[]}`),
		"economy.shop": []byte(`{"offers": [
		  {"id":"a","cost":[{"currency":"coin","amount":1}],"grants":[{"currency":"ticket","amount":1}],"limit":{"count":0},"window":{}},
		  {"id":"b","cost":[{"currency":"ticket","amount":1}],"grants":[{"currency":"coin","amount":1}],"limit":{"count":0},"window":{}}]}`),
	})
	if err == nil {
		t.Fatal("two offers that pay each other's currency were accepted")
	}
	if want := "form a loop"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want it to name the loop", err)
	}
}
