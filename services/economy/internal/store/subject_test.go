package store_test

import (
	"encoding/json"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

func (f *richFixture) buy(player uuid.UUID, offer, key string) error {
	_, err := f.ledger.Purchase(f.ctx, ledger.PurchaseRequest{PlayerID: player, OfferID: offer, Quantity: 1, Key: key})
	return err
}
func countWhere(t *testing.T, f *richFixture, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := f.db.Pool.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// TestEraseSubjectAnonymisesTheBooksAndDeletesState: after an erase the player id is nowhere,
// the ledger still reconciles and holds the same entries, and a repeat erases nothing.
func TestEraseSubjectAnonymisesTheBooksAndDeletesState(t *testing.T) {
	f := newRich(t)
	p := uuid.New()
	other := uuid.New()
	f.seed(t, p, 3)
	f.seed(t, other, 1)
	if err := f.buy(p, "ticket.single", "buy-"+p.String()); err != nil {
		t.Fatalf("purchase: %v", err)
	}
	if _, err := f.ledger.Roll(f.ctx, ledger.RollRequest{PlayerID: p, PoolID: "stacking", Count: 1, Key: "roll"}); err != nil {
		t.Fatalf("roll: %v", err)
	}

	exp, err := f.db.ExportSubject(f.ctx, p)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if len(exp.Data["ledger_accounts"]) == 0 || len(exp.Data["ledger_entries"]) == 0 ||
		len(exp.Data["offer_purchases"]) != 1 || len(exp.Data["gacha_rolls"]) != 1 || len(exp.Data["idempotency"]) == 0 {
		t.Fatalf("export is missing sections: %v", sectionSizes(exp))
	}
	var row map[string]any
	if err := json.Unmarshal(exp.Data["offer_purchases"][0], &row); err != nil {
		t.Fatal(err)
	}
	if _, leaked := row["player_id"]; leaked || row["offer_id"] != "ticket.single" {
		t.Fatalf("offer purchase row = %v", row)
	}

	entriesBefore := countWhere(t, f, `SELECT count(*) FROM ledger_entry`)
	eventsBefore := countWhere(t, f, `SELECT count(*) FROM inventory_event`)

	actions, err := f.db.EraseSubject(f.ctx, p)
	if err != nil {
		t.Fatalf("erase: %v", err)
	}
	byKey := map[string]store.SubjectAction{}
	for _, a := range actions {
		byKey[a.Table+"/"+a.Rule] = a
	}
	if byKey["ledger_account/anonymised"].Rows == 0 || byKey["idempotency/deleted"].Rows == 0 || byKey["offer_purchase/anonymised"].Rows != 1 {
		t.Fatalf("erase actions = %+v", actions)
	}

	for _, q := range []string{
		`SELECT count(*) FROM ledger_account WHERE owner_id = $1::uuid`,
		`SELECT count(*) FROM inventory_item WHERE player_id = $1::uuid`,
		`SELECT count(*) FROM inventory_event WHERE player_id = $1::uuid`,
		`SELECT count(*) FROM offer_purchase WHERE player_id = $1::uuid`,
		`SELECT count(*) FROM gacha_roll WHERE player_id = $1::uuid`,
		`SELECT count(*) FROM idempotency WHERE player_id = $1::uuid`,
		`SELECT count(*) FROM ledger_budget WHERE player_id = $1::uuid`,
		`SELECT count(*) FROM gacha_pity WHERE player_id = $1::uuid`,
		`SELECT count(*) FROM offer_purchase WHERE strpos(key, $1::text) > 0`,
	} {
		if n := countWhere(t, f, q, p.String()); n != 0 {
			t.Errorf("%s = %d after erase, want 0", q, n)
		}
	}
	if n := countWhere(t, f, `SELECT count(*) FROM ledger_entry`); n != entriesBefore {
		t.Errorf("ledger entries %d -> %d: the ledger is append-only and keeps every amount", entriesBefore, n)
	}
	if n := countWhere(t, f, `SELECT count(*) FROM inventory_event`); n != eventsBefore {
		t.Errorf("inventory events %d -> %d", eventsBefore, n)
	}
	imbalances, err := f.db.Reconcile(f.ctx)
	if err != nil || len(imbalances) != 0 {
		t.Fatalf("reconcile after erase = %v, %v; want no imbalance", imbalances, err)
	}
	if got := f.balance(t, other, "coin"); got != 100 {
		t.Errorf("another player's balance changed: %d", got)
	}

	again, err := f.db.EraseSubject(f.ctx, p)
	if err != nil {
		t.Fatalf("second erase: %v", err)
	}
	for _, a := range again {
		if a.Rows != 0 {
			t.Errorf("second erase touched %d rows of %s (%s)", a.Rows, a.Table, a.Rule)
		}
	}
	exp, err = f.db.ExportSubject(f.ctx, p)
	if err != nil {
		t.Fatalf("export after erase: %v", err)
	}
	for name, rows := range exp.Data {
		if len(rows) != 0 {
			t.Errorf("export after erase still has %d rows in %s", len(rows), name)
		}
	}
}

// TestAppendOnlyStillRefusesOutsideAnErase: the erase's exception needs the transaction setting,
// and even with it only the player id and ref may change.
func TestAppendOnlyStillRefusesOutsideAnErase(t *testing.T) {
	f := newRich(t)
	p := uuid.New()
	f.seed(t, p, 1)
	if _, err := f.db.Pool.Exec(f.ctx, `UPDATE ledger_entry SET ref = 'x'`); err == nil {
		t.Fatal("an UPDATE of ledger_entry outside an erase was accepted")
	}
	tx, err := f.db.Pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SET LOCAL economy.subject_erase = 'on'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(f.ctx, `UPDATE ledger_entry SET delta = delta * 2`); err == nil {
		t.Fatal("an erase transaction changed an amount")
	}
}

func sectionSizes(e store.SubjectExport) map[string]int {
	out := map[string]int{}
	for k, v := range e.Data {
		out[k] = len(v)
	}
	return out
}
