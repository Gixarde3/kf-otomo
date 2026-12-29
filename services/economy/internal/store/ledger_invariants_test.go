package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// The property and concurrency tests share this file's rules and invariant checks.
// They run against the Postgres testdb opens, never a fake: the properties under test (a
// balance row is the lock, a trigger refuses a negative player account, a primary key is the
// replay rule) are properties of the database as much as of the Go code.

// The documents these tests run under, in the shape a deployment publishes them.
const (
	invRulesDoc = `{
	  "currencies": ["coin", "ticket", "shard"],
	  "items": [
	    {"id": "dust", "stackable": true, "max_stack": 100000000},
	    {"id": "skin:1", "stackable": false},
	    {"id": "skin:2", "stackable": false}
	  ],
	  "classes": {
	    "match.default": [{"currency": "coin", "amount": 100}],
	    "loot.small": [{"currency": "coin", "amount": 25}],
	    "test.bank": [{"currency": "coin", "amount": 100000}]
	  },
	  "ceilings": [{"faucet": "*", "currency": "coin", "amount": 1000000000, "window": "24h"}]
	}`

	invShopDoc = `{
	  "offers": [
	    {"id": "ticket.one", "cost": [{"currency": "coin", "amount": 100}],
	     "grants": [{"currency": "ticket", "amount": 1}], "limit": {"count": 0}, "window": {}},
	    {"id": "ticket.capped", "cost": [{"currency": "coin", "amount": 50}],
	     "grants": [{"currency": "ticket", "amount": 1}], "limit": {"count": 3, "window": "168h"}, "window": {}}
	  ]
	}`

	// gem: a ticket a draw; the first entry is the common one, a draw index of 0 always lands on
	// it, and after 4 misses the 5th draw is forced onto the rare ones. A rare is a possession,
	// so a second one converts to 5 shards.
	invGachaDoc = `{
	  "pools": [
	    {"id": "gem", "cost": [{"currency": "ticket", "amount": 1}],
	     "entries": [
	       {"item": "dust", "weight": 8, "rarity": "common"},
	       {"item": "skin:1", "weight": 1, "rarity": "rare"},
	       {"item": "skin:2", "weight": 1, "rarity": "rare"}
	     ],
	     "pity": {"after": 4, "rarity": "rare"},
	     "duplicates": {"policy": "currency", "currency": "shard", "amount": 5},
	     "window": {}}
	  ]
	}`

	invPityAfter = 4
)

// econ is one test's ledger over a truncated Postgres, with the documents above loaded.
type econ struct {
	db     *store.DB
	ledger *store.Ledger
	ctx    context.Context
}

func newEcon(t testing.TB) *econ {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules: []byte(invRulesDoc),
		rules.NamespaceShop:  []byte(invShopDoc),
		rules.NamespaceGacha: []byte(invGachaDoc),
	}, "1", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	return &econ{db: db, ctx: ctx, ledger: store.NewLedger(db, func() *rules.Set { return set }, nil)}
}

// fund pays a player coin through the grant path, one 100000-coin bank class a time.
func (e *econ) fund(t testing.TB, player uuid.UUID, banks int) {
	t.Helper()
	for i := 0; i < banks; i++ {
		if _, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{
			PlayerID: player, Key: fmt.Sprintf("fund-%d", i), Op: ledger.OpGrant, Reason: "test", Class: "test.bank",
		}); err != nil {
			t.Fatalf("fund: %v", err)
		}
	}
}

// balance is the player's cached balance in a currency, 0 when the account does not exist.
func (e *econ) balance(t testing.TB, player uuid.UUID, currency string) int64 {
	t.Helper()
	var out int64
	err := e.db.Pool.QueryRow(e.ctx, `
		SELECT b.balance FROM ledger_account a JOIN ledger_balance b ON b.account_id = a.id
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

func (e *econ) count(t testing.TB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := e.db.Pool.QueryRow(e.ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// assertLedgerSound checks the invariants that must hold whenever no write is in flight:
//
//  1. double entry: within every transaction (txn_id), the entries of each currency sum to zero;
//  2. projection: every account's cached balance equals the sum of its entries, and no account
//     is missing its cache row — checked here in SQL independently of, and then again through,
//     store.Reconcile, which must agree and must report the right number of accounts compared;
//  3. no player account is negative (the table's trigger refuses it; this proves it held);
//  4. conservation: all balances together sum to zero, because every pair is balanced.
//
// It fails if the ledger is empty, so a test that never wrote cannot pass it vacuously.
func (e *econ) assertLedgerSound(t testing.TB, label string) {
	t.Helper()
	if n := e.count(t, `SELECT count(*) FROM ledger_entry`); n == 0 {
		t.Fatalf("%s: the ledger is empty; the invariants would hold vacuously", label)
	}
	for _, v := range e.violations(t) {
		t.Errorf("%s: %s", label, v)
	}
}

// violations is the checks themselves, returned rather than reported so a test can prove they
// fire on a corrupted ledger.
func (e *econ) violations(t testing.TB) []string {
	t.Helper()
	var out []string
	bad := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if n := e.count(t, `
		SELECT count(*) FROM (
		  SELECT e.txn_id FROM ledger_entry e JOIN ledger_account a ON a.id = e.account_id
		  GROUP BY e.txn_id, a.currency HAVING SUM(e.delta) <> 0) unbalanced`); n != 0 {
		bad("%d (transaction, currency) groups whose entries do not sum to zero", n)
	}
	if n := e.count(t, `
		SELECT count(*) FROM (
		  SELECT a.id FROM ledger_account a
		  LEFT JOIN ledger_balance b ON b.account_id = a.id
		  LEFT JOIN ledger_entry e ON e.account_id = a.id
		  GROUP BY a.id, b.account_id, b.balance
		  HAVING b.account_id IS NULL OR b.balance <> COALESCE(SUM(e.delta), 0)) drift`); n != 0 {
		bad("%d accounts whose cached balance differs from the sum of their entries", n)
	}
	if n := e.count(t, `
		SELECT count(*) FROM ledger_balance b JOIN ledger_account a ON a.id = b.account_id
		WHERE a.owner_kind = 'player' AND b.balance < 0`); n != 0 {
		bad("%d player accounts are negative", n)
	}
	if n := e.count(t, `SELECT COALESCE(SUM(balance), 0) FROM ledger_balance`); n != 0 {
		bad("balances sum to %d, want 0 (money was created or destroyed)", n)
	}

	report, err := e.db.ReconcileReport(e.ctx)
	if err != nil {
		t.Fatalf("ReconcileReport: %v", err)
	}
	if len(report.Imbalances) != 0 {
		bad("Reconcile reported drift on a sound ledger: %+v", report.Imbalances)
	}
	if accounts := e.count(t, `SELECT count(*) FROM ledger_account`); report.Checked != accounts {
		bad("Reconcile compared %d accounts, there are %d", report.Checked, accounts)
	}
	return out
}
