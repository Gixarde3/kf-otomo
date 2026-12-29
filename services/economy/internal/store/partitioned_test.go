package store_test

import (
	"database/sql"
	"fmt"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// The journal and the budget rows partitioned by player (migrations 00018 and 00019, design/46 §3).
// The old tables are still the ones the ledger writes; these tests hold the promises the expand step
// makes about the new ones: every row reaches them in the writer's transaction, both sides of a pair
// are filed under the call's player, older rows are copied once, and the reads that moved to them
// answer what the old tables would.

// TestPartitionedJournalMirrorsEveryWrite grants to several players and spends from one, then checks
// that the partitioned tables hold exactly the old tables' rows, each transaction under its player
// and in that player's one partition.
func TestPartitionedJournalMirrorsEveryWrite(t *testing.T) {
	f := newFixture(t, testCeilings)
	players := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for i, p := range players {
		if _, err := f.grant(t, p, fmt.Sprintf("g-%d", i)); err != nil {
			t.Fatalf("grant %d: %v", i, err)
		}
	}
	if _, err := f.grant(t, players[0], "g-again"); err != nil {
		t.Fatalf("second grant: %v", err)
	}
	if _, err := f.ledger.SpendDebit(f.ctx, ledger.SpendRequest{PlayerID: players[0], Key: "s-1", Reason: "test",
		Costs: []ledger.Cost{{Currency: "coin", Amount: 30}}}); err != nil {
		t.Fatalf("spend: %v", err)
	}

	count := func(q string) int {
		t.Helper()
		var n int
		if err := f.db.Pool.QueryRow(f.ctx, q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}

	// Same rows, both ways round.
	for _, q := range []string{
		`SELECT count(*)::int FROM (SELECT id, txn_id, account_id, delta, reason, ref, created_at FROM ledger_entry
		  EXCEPT SELECT id, txn_id, account_id, delta, reason, ref, created_at FROM ledger_entry_by_player) d`,
		`SELECT count(*)::int FROM (SELECT id, txn_id, account_id, delta, reason, ref, created_at FROM ledger_entry_by_player
		  EXCEPT SELECT id, txn_id, account_id, delta, reason, ref, created_at FROM ledger_entry) d`,
		`SELECT count(*)::int FROM (SELECT player_id, id, currency, faucet, amount, granted_at FROM ledger_budget
		  EXCEPT SELECT player_id, id, currency, faucet, amount, granted_at FROM ledger_budget_by_player) d`,
		`SELECT count(*)::int FROM (SELECT player_id, id, currency, faucet, amount, granted_at FROM ledger_budget_by_player
		  EXCEPT SELECT player_id, id, currency, faucet, amount, granted_at FROM ledger_budget) d`,
	} {
		if n := count(q); n != 0 {
			t.Errorf("%d rows differ between the old and the partitioned table:\n%s", n, q)
		}
	}
	if n := count(`SELECT count(*)::int FROM ledger_entry_by_player`); n != 10 {
		t.Errorf("partitioned entries = %d, want 10 (four grants and a spend, two sides each)", n)
	}

	// Every entry of a call, the faucet's and the sink's side included, is filed under the call's
	// player, and that player's rows sit in one partition.
	if n := count(`
		SELECT count(*)::int FROM ledger_entry_by_player e
		WHERE e.player_id <> (
		    SELECT a.owner_id FROM ledger_entry_by_player p JOIN ledger_account a ON a.id = p.account_id
		    WHERE p.txn_id = e.txn_id AND a.owner_kind = 'player')`); n != 0 {
		t.Errorf("%d entries are filed under a player other than their call's", n)
	}
	if n := count(`
		SELECT count(*)::int FROM (
		    SELECT player_id FROM ledger_entry_by_player GROUP BY player_id
		    HAVING count(DISTINCT tableoid) > 1) d`); n != 0 {
		t.Errorf("%d players have entries in more than one partition", n)
	}

	// The reads that moved: history, reconciliation, and the budget window (a third grant to
	// players[0] would cross the 250 ceiling, which it can only know from the partitioned rows).
	rows, err := f.ledger.History(f.ctx, players[0], 10)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(rows) != 3 {
		t.Errorf("history = %d rows, want 3 (two grants and a spend, the player's side only)", len(rows))
	}
	for _, r := range rows {
		if r.OwnerKind != "player" {
			t.Errorf("history carries a %s entry", r.OwnerKind)
		}
	}
	report, err := f.db.ReconcileReport(f.ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(report.Imbalances) != 0 {
		t.Errorf("reconcile found %d imbalances on a clean ledger: %+v", len(report.Imbalances), report.Imbalances)
	}
	if _, err := f.grant(t, players[0], "g-over"); err == nil {
		t.Error("a grant over the ceiling was paid: the budget window did not see the partitioned rows")
	}

	// Append-only, like the old journal.
	if _, err := f.db.Pool.Exec(f.ctx, `UPDATE ledger_entry_by_player SET delta = 1`); err == nil {
		t.Error("ledger_entry_by_player accepted an UPDATE")
	}
	if _, err := f.db.Pool.Exec(f.ctx, `DELETE FROM ledger_entry_by_player`); err == nil {
		t.Error("ledger_entry_by_player accepted a DELETE")
	}
}

// TestPartitionedBackfillCopiesOlderRows writes rows the way the previous release did, on a schema
// without 00018, then migrates and checks 00019 copied them, the faucet's side under the player.
func TestPartitionedBackfillCopiesOlderRows(t *testing.T) {
	db, ctx := testdb.Open(t)
	player := uuid.New()
	faucet := uuid.MustParse("00000000-0000-7000-8000-0000000000fa")
	playerAcct, faucetAcct, txn := uuid.New(), uuid.New(), uuid.New()
	playerEntry, faucetEntry, budget := uuid.New(), uuid.New(), uuid.New()

	testdb.WithLock(t, testdb.URL(t), func(sdb *sql.DB) {
		defer func() {
			if err := testdb.Goose().Up(sdb, "."); err != nil {
				t.Fatalf("goose up: %v", err)
			}
		}()
		if err := testdb.Goose().DownTo(sdb, ".", 17); err != nil {
			t.Fatalf("down to 17: %v", err)
		}
		if _, err := sdb.Exec(`TRUNCATE ledger_entry, ledger_balance, ledger_account, ledger_budget`); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO ledger_account (id, owner_kind, owner_id, currency) VALUES ($1, 'player', $2, 'coin'), ($3, 'system:faucet', $4, 'coin')`,
				[]any{playerAcct.String(), player.String(), faucetAcct.String(), faucet.String()}},
			{`INSERT INTO ledger_entry (id, txn_id, account_id, delta, reason) VALUES ($1, $3, $4, 100, 'old'), ($2, $3, $5, -100, 'old')`,
				[]any{playerEntry.String(), faucetEntry.String(), txn.String(), playerAcct.String(), faucetAcct.String()}},
			{`INSERT INTO ledger_budget (id, player_id, currency, faucet, amount) VALUES ($1, $2, 'coin', 'match.default', 100)`,
				[]any{budget.String(), player.String()}},
		} {
			if _, err := sdb.Exec(q.sql, q.args...); err != nil {
				t.Fatalf("%s: %v", q.sql, err)
			}
		}
	})

	var n int
	if err := db.Pool.QueryRow(ctx, `
		SELECT count(*)::int FROM ledger_entry_by_player
		WHERE player_id = $1::uuid AND id IN ($2::uuid, $3::uuid)`,
		player.String(), playerEntry.String(), faucetEntry.String()).Scan(&n); err != nil {
		t.Fatalf("read the copied entries: %v", err)
	}
	if n != 2 {
		t.Errorf("copied entries under the player = %d, want 2 (both sides of the older grant)", n)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT count(*)::int FROM ledger_budget_by_player WHERE player_id = $1::uuid AND id = $2::uuid`,
		player.String(), budget.String()).Scan(&n); err != nil {
		t.Fatalf("read the copied budget row: %v", err)
	}
	if n != 1 {
		t.Errorf("copied budget rows = %d, want 1", n)
	}
	testdb.Truncate(t, db, ctx)
}
