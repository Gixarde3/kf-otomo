package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/payments"
	"github.com/otomo-live/otomo/services/economy/internal/players"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

const purchaseRulesDoc = `{
  "currencies": ["gems", "gold"],
  "items": [{"id": "skin.a", "stackable": false}, {"id": "token", "stackable": true}],
  "classes": {"seed.gems": [{"currency": "gems", "amount": 500}]},
  "ceilings": [{"faucet": "*", "currency": "gold", "amount": 1000, "window": "24h"}]
}`

const purchaseProductsDoc = `{
  "refund_policy": "flag",
  "products": [
    {"id": "gems.100", "stores": {"apple": "com.example.gems100", "google": "gems_100", "stripe": "price_gems_100"},
     "grants": [{"currency": "gems", "amount": 100}], "value": 199},
    {"id": "gems.100.debt", "stores": {"apple": "com.example.gems100.debt"}, "grants": [{"currency": "gems", "amount": 100}],
     "value": 199, "refund_policy": "debt"},
    {"id": "gems.100.claw", "stores": {"apple": "com.example.gems100.claw"}, "grants": [{"currency": "gems", "amount": 100}],
     "value": 199, "refund_policy": "clawback"},
    {"id": "bundle.skin", "kind": "non_consumable", "stores": {"apple": "com.example.skin"},
     "grants": [{"item": "skin.a", "amount": 1}, {"item": "token", "amount": 5}], "value": 499},
    {"id": "gold.big", "stores": {"apple": "com.example.gold"}, "grants": [{"currency": "gold", "amount": 5000}], "value": 999}
  ]
}`

type purchaseFixture struct {
	db     *store.DB
	ctx    context.Context
	set    *rules.Set
	ledger *store.Ledger
	n      int
}

func newPurchaseFixture(t *testing.T) *purchaseFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules:         []byte(purchaseRulesDoc),
		rules.NamespaceStoreProducts: []byte(purchaseProductsDoc),
	}, "r1", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	return &purchaseFixture{db: db, ctx: ctx, set: set, ledger: store.NewLedger(db, func() *rules.Set { return set }, nil)}
}

func (f *purchaseFixture) buy(t *testing.T, player uuid.UUID, productID string, txn string) (store.StorePurchaseResult, error) {
	t.Helper()
	prod, ok := f.set.StoreProducts().Product(productID)
	if !ok {
		t.Fatalf("no product %q", productID)
	}
	return f.ledger.RecordStorePurchase(f.ctx, store.StorePurchaseRequest{
		PlayerID: player, Product: prod, Policy: f.set.StoreProducts().PolicyFor(prod), Actor: "player",
		Txn: payments.Transaction{Store: payments.StoreApple, TransactionID: txn, OriginalID: txn, StoreProductID: prod.Stores["apple"],
			Quantity: 1, PurchasedAt: time.Now(), Environment: payments.EnvProduction, PriceMicros: 1990000, PriceCurrency: "EUR",
			State: payments.StatePurchased},
	})
}

func (f *purchaseFixture) balance(t *testing.T, player uuid.UUID, currency string) int64 {
	t.Helper()
	w, err := f.ledger.Wallet(f.ctx, player)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range w {
		if b.Currency == currency {
			return b.Balance
		}
	}
	return 0
}

func (f *purchaseFixture) spend(t *testing.T, player uuid.UUID, currency string, amount int64) {
	t.Helper()
	f.n++
	if _, err := f.ledger.SpendDebit(f.ctx, ledger.SpendRequest{PlayerID: player, Key: "spend-" + string(rune('a'+f.n)), Reason: "test",
		Costs: []ledger.Cost{{Currency: currency, Amount: amount}}}); err != nil {
		t.Fatalf("spend: %v", err)
	}
}

func (f *purchaseFixture) reconciled(t *testing.T) {
	t.Helper()
	bad, err := f.db.Reconcile(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) != 0 {
		t.Fatalf("the books do not reconcile: %+v", bad)
	}
}

// TestStorePurchaseGrantsOnceAndOnlyToItsPlayer: a transaction is granted once, a replay grants
// nothing, and another player submitting the same transaction is refused.
func TestStorePurchaseGrantsOnceAndOnlyToItsPlayer(t *testing.T) {
	f := newPurchaseFixture(t)
	p := uuid.New()
	res, err := f.buy(t, p, "gems.100", "1000001")
	if err != nil {
		t.Fatal(err)
	}
	if res.Replayed || res.Purchase.State != store.PurchaseGranted || res.Purchase.Value != 199 || res.Purchase.PriceMicros != 1990000 {
		t.Fatalf("first: %+v", res)
	}
	if len(res.Purchase.Granted.Currencies) != 1 || res.Purchase.Granted.Currencies[0].Amount != 100 {
		t.Errorf("granted %+v", res.Purchase.Granted)
	}
	again, err := f.buy(t, p, "gems.100", "1000001")
	if err != nil || !again.Replayed || again.Purchase.ID != res.Purchase.ID {
		t.Fatalf("replay: %+v %v", again, err)
	}
	if got := f.balance(t, p, "gems"); got != 100 {
		t.Errorf("gems = %d after a replay, want 100", got)
	}
	if _, err := f.buy(t, uuid.New(), "gems.100", "1000001"); !errors.Is(err, store.ErrPurchaseOwnedByOther) {
		t.Errorf("another player: %v", err)
	}
	events, err := f.ledger.StorePurchaseEvents(f.ctx, []uuid.UUID{res.Purchase.ID})
	if err != nil || len(events[res.Purchase.ID]) != 1 || events[res.Purchase.ID][0].Kind != store.EventGranted {
		t.Errorf("events %+v %v", events, err)
	}
	f.reconciled(t)
}

// TestRefundPolicies: what each policy does with a grant the player has partly spent.
func TestRefundPolicies(t *testing.T) {
	f := newPurchaseFixture(t)

	// Unspent: everything comes back, whatever the policy, and nothing is flagged.
	p := uuid.New()
	res, _ := f.buy(t, p, "gems.100", "t-unspent")
	got, changed, err := f.ledger.ReverseStorePurchase(f.ctx, store.ReverseRequest{PurchaseID: res.Purchase.ID, Kind: store.EventRefund, Actor: "store"})
	if err != nil || !changed || got.State != store.PurchaseRefunded || got.Review {
		t.Fatalf("unspent refund: %+v %v %v", got, changed, err)
	}
	if f.balance(t, p, "gems") != 0 || got.Reversal.Taken[0].Amount != 100 || len(got.Reversal.Shortfall) != 0 {
		t.Errorf("unspent: balance %d reversal %+v", f.balance(t, p, "gems"), got.Reversal)
	}
	// A second refund changes nothing.
	if _, changed, err := f.ledger.ReverseStorePurchase(f.ctx, store.ReverseRequest{PurchaseID: res.Purchase.ID, Kind: store.EventRefund, Actor: "store"}); err != nil || changed {
		t.Errorf("second refund: changed %v %v", changed, err)
	}

	// flag: 60 spent, 40 taken back, the 60 short flagged for review; never negative.
	p = uuid.New()
	res, _ = f.buy(t, p, "gems.100", "t-flag")
	f.spend(t, p, "gems", 60)
	got, _, err = f.ledger.ReverseStorePurchase(f.ctx, store.ReverseRequest{PurchaseID: res.Purchase.ID, Kind: store.EventRevoke, Actor: "store"})
	if err != nil || got.State != store.PurchaseRevoked || !got.Review || got.Reversal.Taken[0].Amount != 40 || got.Reversal.Shortfall[0].Amount != 60 {
		t.Fatalf("flag: %+v %v", got, err)
	}
	if b := f.balance(t, p, "gems"); b != 0 {
		t.Errorf("flag: balance %d", b)
	}

	// clawback: the same, written off, no review.
	p = uuid.New()
	res, _ = f.buy(t, p, "gems.100.claw", "t-claw")
	f.spend(t, p, "gems", 60)
	got, _, _ = f.ledger.ReverseStorePurchase(f.ctx, store.ReverseRequest{PurchaseID: res.Purchase.ID, Kind: store.EventRefund, Actor: "store"})
	if got.Review || got.Reversal.Shortfall[0].Amount != 60 || len(got.Reversal.Debt) != 0 {
		t.Errorf("clawback: %+v", got.Reversal)
	}

	// debt: the 60 short is owed, and the next purchase pays it off before crediting.
	p = uuid.New()
	res, _ = f.buy(t, p, "gems.100.debt", "t-debt")
	f.spend(t, p, "gems", 60)
	got, _, _ = f.ledger.ReverseStorePurchase(f.ctx, store.ReverseRequest{PurchaseID: res.Purchase.ID, Kind: store.EventRefund, Actor: "store"})
	if got.Review || len(got.Reversal.Debt) != 1 || got.Reversal.Debt[0].Amount != 60 {
		t.Fatalf("debt: %+v", got.Reversal)
	}
	debts, _ := f.ledger.StoreDebts(f.ctx, p)
	if len(debts) != 1 || debts[0].Amount != 60 {
		t.Fatalf("debts %+v", debts)
	}
	if _, err := f.buy(t, p, "gems.100", "t-debt-2"); err != nil {
		t.Fatal(err)
	}
	if b := f.balance(t, p, "gems"); b != 40 {
		t.Errorf("after the next purchase: gems = %d, want 100 - 60 owed = 40", b)
	}
	debts, _ = f.ledger.StoreDebts(f.ctx, p)
	if len(debts) != 0 {
		t.Errorf("debt not paid off: %+v", debts)
	}
	f.reconciled(t)
}

// TestRefundTakesBackItems: plain items come back as far as they are held.
func TestRefundTakesBackItems(t *testing.T) {
	f := newPurchaseFixture(t)
	p := uuid.New()
	res, err := f.buy(t, p, "bundle.skin", "t-skin")
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := f.ledger.ReverseStorePurchase(f.ctx, store.ReverseRequest{PurchaseID: res.Purchase.ID, Kind: store.EventRefund, Actor: "store"})
	if err != nil || len(got.Reversal.ItemsTaken) != 2 || len(got.Reversal.ItemsShort) != 0 {
		t.Fatalf("%+v %v", got.Reversal, err)
	}
	owns, err := f.ledger.Owns(f.ctx, p, "skin.a")
	if err != nil || owns {
		t.Errorf("still owns the skin: %v %v", owns, err)
	}
}

// TestHeldPurchases: a ceiling refusal and the minors' cap both hold a purchase (recorded, nothing
// granted, flagged), and staff can grant it again or reverse it.
func TestHeldPurchases(t *testing.T) {
	f := newPurchaseFixture(t)
	p := uuid.New()
	res, err := f.buy(t, p, "gold.big", "t-gold")
	if err != nil {
		t.Fatal(err)
	}
	if res.Purchase.State != store.PurchaseHeld || res.Purchase.HeldReason != "budget_exceeded" || !res.Purchase.Review || f.balance(t, p, "gold") != 0 {
		t.Fatalf("over the ceiling: %+v", res.Purchase)
	}
	if _, _, err := f.ledger.RegrantStorePurchase(f.ctx, res.Purchase.ID, store.EventStaffRegrant, "staff:a", "why"); !errors.Is(err, ledger.ErrBudgetExceeded) {
		t.Errorf("regrant still over the ceiling: %v", err)
	}
	got, changed, err := f.ledger.ReverseStorePurchase(f.ctx, store.ReverseRequest{PurchaseID: res.Purchase.ID, Kind: store.EventStaffRefund, Actor: "staff:a", Reason: "refunded at the store"})
	if err != nil || !changed || got.State != store.PurchaseRevoked {
		t.Errorf("reverse a held purchase: %+v %v %v", got, changed, err)
	}

	ages := &fakeAges{state: players.AgeMinor}
	f.ledger.WithMinorCaps(&store.MinorCaps{PurchaseCap: 300, Window: 720 * time.Hour, Ages: ages})
	m := uuid.New()
	if allowed, left, err := f.ledger.PurchaseCapRemaining(f.ctx, m, 199); err != nil || !allowed || left == nil || *left != 300 {
		t.Fatalf("check: %v %v %v", allowed, left, err)
	}
	if _, err := f.buy(t, m, "gems.100", "m-1"); err != nil {
		t.Fatal(err)
	}
	if allowed, _, _ := f.ledger.PurchaseCapRemaining(f.ctx, m, 199); allowed {
		t.Error("check after 199 of 300: allowed")
	}
	held, err := f.buy(t, m, "gems.100", "m-2")
	if !errors.Is(err, ledger.ErrMinorSpendLimit) || held.Purchase.State != store.PurchaseHeld || held.Purchase.HeldReason != "minor_spend_limit" {
		t.Fatalf("over the cap: %+v %v", held.Purchase, err)
	}
	if b := f.balance(t, m, "gems"); b != 100 {
		t.Errorf("gems = %d, want only the first purchase's 100", b)
	}
	// Staff grant it by hand (the cap is a purchase-time rule, not a regrant one).
	got, changed, err = f.ledger.RegrantStorePurchase(f.ctx, held.Purchase.ID, store.EventStaffRegrant, "staff:a", "parent confirmed")
	if err != nil || !changed || got.State != store.PurchaseGranted || got.Review || f.balance(t, m, "gems") != 200 {
		t.Errorf("regrant: %+v %v %v", got, changed, err)
	}
	f.reconciled(t)
}

// TestPurchaseSubjectEraseKeepsTheTransaction: an erase anonymises the purchase and keeps its
// transaction id, so a later refund still finds it and reverses against the anonymous accounts.
func TestPurchaseSubjectEraseKeepsTheTransaction(t *testing.T) {
	f := newPurchaseFixture(t)
	p := uuid.New()
	res, _ := f.buy(t, p, "gems.100", "t-erase")
	exp, err := f.db.ExportSubject(f.ctx, p)
	if err != nil || len(exp.Data["store_purchases"]) != 1 || len(exp.Data["store_purchase_events"]) != 1 {
		t.Fatalf("export: %v %v", exp.Data["store_purchases"], err)
	}
	if _, err := f.db.EraseSubject(f.ctx, p); err != nil {
		t.Fatal(err)
	}
	list, _ := f.ledger.StorePurchases(f.ctx, p, 10)
	if len(list) != 0 {
		t.Errorf("the erased player still has %d purchases", len(list))
	}
	found, err := f.ledger.FindStorePurchase(f.ctx, payments.StoreApple, "t-erase", "")
	if err != nil || found.ID != res.Purchase.ID || found.PlayerID == p {
		t.Fatalf("after erase: %+v %v", found, err)
	}
	if _, _, err := f.ledger.ReverseStorePurchase(f.ctx, store.ReverseRequest{PurchaseID: found.ID, Kind: store.EventRefund, Actor: "store"}); err != nil {
		t.Errorf("refund after erase: %v", err)
	}
	f.reconciled(t)
}

// TestNotificationsAndCheckoutsAgeOut: the applied-notification records and open checkouts are swept.
func TestNotificationsAndCheckoutsAgeOut(t *testing.T) {
	f := newPurchaseFixture(t)
	if err := f.ledger.RecordNotification(f.ctx, "apple", "n1", "REFUND", "reversed"); err != nil {
		t.Fatal(err)
	}
	if seen, _ := f.ledger.NotificationSeen(f.ctx, "apple", "n1"); !seen {
		t.Fatal("not seen")
	}
	id, err := f.ledger.CreateCheckout(f.ctx, uuid.New(), "stripe", "gems.100")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Pool.Exec(f.ctx, `UPDATE payment_notification SET received_at = now() - interval '40 days'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Pool.Exec(f.ctx, `UPDATE payment_checkout SET created_at = now() - interval '40 days' WHERE id = $1::uuid`, id.String()); err != nil {
		t.Fatal(err)
	}
	deleted, ran, err := f.db.SweepRetention(f.ctx, store.RetentionPolicy{PaymentNotifications: 720 * time.Hour, OpenCheckouts: 720 * time.Hour})
	if err != nil || !ran || deleted["payment_notification"] != 1 || deleted["payment_checkout"] != 1 {
		t.Errorf("sweep: %v %v %v", deleted, ran, err)
	}
}
