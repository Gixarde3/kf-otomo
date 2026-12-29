package store_test

import (
	"database/sql"
	"fmt"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// TestEraseLeavesNoTraceInThePartitionedCopies: a subject erase (design/41) anonymises the old
// journal and deletes the budget rows; the partitioned copies (migration 00018) must follow, which
// moves the player's entries to the anonymous owner's partition (a change of the partition key).
func TestEraseLeavesNoTraceInThePartitionedCopies(t *testing.T) {
	f := newFixture(t, testCeilings)
	player, other := uuid.New(), uuid.New()
	for i, p := range []uuid.UUID{player, player, other} {
		if _, err := f.ledger.Grant(f.ctx, ledger.GrantRequest{PlayerID: p, Key: fmt.Sprintf("e-%d", i), Op: ledger.OpGrant,
			Reason: "test", Class: "match.default", Ref: "match-for-" + p.String()}); err != nil {
			t.Fatalf("grant %d: %v", i, err)
		}
	}
	if _, err := f.ledger.SpendDebit(f.ctx, ledger.SpendRequest{PlayerID: player, Key: "e-s", Reason: "test",
		Ref: "spend-by-" + player.String(), Costs: []ledger.Cost{{Currency: "coin", Amount: 30}}}); err != nil {
		t.Fatalf("spend: %v", err)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := f.db.Pool.QueryRow(f.ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	before := count(`SELECT count(*)::int FROM ledger_entry_by_player`)

	if _, err := f.db.EraseSubject(f.ctx, player); err != nil {
		t.Fatalf("erase: %v", err)
	}

	if n := count(`SELECT count(*)::int FROM ledger_entry_by_player WHERE player_id = $1::uuid OR strpos(ref, $1::text) > 0`, player.String()); n != 0 {
		t.Errorf("%d partitioned entries still name the erased player", n)
	}
	if n := count(`SELECT count(*)::int FROM ledger_budget_by_player WHERE player_id = $1::uuid`, player.String()); n != 0 {
		t.Errorf("%d partitioned budget rows of the erased player survived", n)
	}
	if n := count(`SELECT count(*)::int FROM ledger_entry_by_player`); n != before {
		t.Errorf("partitioned entries = %d after the erase, want the %d before: an erase keeps every amount", n, before)
	}
	// Each call still sits whole in one partition, under its (now anonymous) player.
	if n := count(`SELECT count(*)::int FROM (SELECT txn_id FROM ledger_entry_by_player GROUP BY txn_id
	               HAVING count(DISTINCT player_id) > 1 OR count(DISTINCT tableoid) > 1) d`); n != 0 {
		t.Errorf("%d calls are split across players or partitions after the erase", n)
	}
	for _, q := range []string{
		`SELECT count(*)::int FROM (SELECT id, txn_id, account_id, delta, reason, ref FROM ledger_entry
		  EXCEPT SELECT id, txn_id, account_id, delta, reason, ref FROM ledger_entry_by_player) d`,
		`SELECT count(*)::int FROM (SELECT player_id, id FROM ledger_budget
		  EXCEPT SELECT player_id, id FROM ledger_budget_by_player) d`,
		`SELECT count(*)::int FROM (SELECT player_id, id FROM ledger_budget_by_player
		  EXCEPT SELECT player_id, id FROM ledger_budget) d`,
	} {
		if n := count(q); n != 0 {
			t.Errorf("%d rows differ between the old and the partitioned table after the erase:\n%s", n, q)
		}
	}
	report, err := f.db.ReconcileReport(f.ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(report.Imbalances) != 0 {
		t.Errorf("reconcile found %d imbalances after the erase", len(report.Imbalances))
	}
	if n := count(`SELECT count(*)::int FROM ledger_entry_by_player WHERE player_id = $1::uuid`, other.String()); n != 2 {
		t.Errorf("the other player's entries = %d, want 2 untouched", n)
	}
	// A plain DELETE is still refused, outside an erase and inside one.
	if _, err := f.db.Pool.Exec(f.ctx, `DELETE FROM ledger_entry_by_player WHERE player_id = $1::uuid`, other.String()); err == nil {
		t.Error("ledger_entry_by_player accepted a DELETE")
	}
	tx, err := f.db.Pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SET LOCAL economy.subject_erase = 'on'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(f.ctx, `DELETE FROM ledger_entry_by_player WHERE player_id = $1::uuid`, other.String()); err == nil {
		t.Error("ledger_entry_by_player accepted a DELETE inside an erase")
	}
}

// TestRetentionSweepDeletesTheBudgetCopies: the retention sweep deletes old ledger_budget rows,
// and their partitioned copies go with them.
func TestRetentionSweepDeletesTheBudgetCopies(t *testing.T) {
	f := newFixture(t, testCeilings)
	player := uuid.New()
	if _, err := f.grant(t, player, "r-1"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	if _, err := f.db.Pool.Exec(f.ctx, `DELETE FROM ledger_budget WHERE player_id = $1::uuid`, player.String()); err != nil {
		t.Fatalf("delete budget rows: %v", err)
	}
	var n int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*)::int FROM ledger_budget_by_player WHERE player_id = $1::uuid`,
		player.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d budget copies outlived their rows", n)
	}
}

// TestBackfillAfterAnEraseFilesUnderTheAnonymousOwner: a player erased before 00018 ran leaves no
// row the backfill could file under their id or that names them.
func TestBackfillAfterAnEraseFilesUnderTheAnonymousOwner(t *testing.T) {
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	player := uuid.New()
	defer testdb.WithLock(t, testdb.URL(t), func(sdb *sql.DB) {
		if err := testdb.Goose().Up(sdb, "."); err != nil {
			t.Errorf("goose up: %v", err)
		}
	})
	testdb.WithLock(t, testdb.URL(t), func(sdb *sql.DB) {
		if err := testdb.Goose().DownTo(sdb, ".", 17); err != nil {
			t.Fatalf("down to 17: %v", err)
		}
		acct, faucet, txn := uuid.New(), uuid.New(), uuid.New()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO ledger_account (id, owner_kind, owner_id, currency) VALUES ($1, 'player', $2, 'coin'), ($3, 'system:faucet', $4, 'coin')`,
				[]any{acct.String(), player.String(), faucet.String(), uuid.New().String()}},
			{`INSERT INTO ledger_entry (id, txn_id, account_id, delta, reason, ref) VALUES ($1, $3, $4, 100, 'old', 'm-' || $6), ($2, $3, $5, -100, 'old', 'm-' || $6)`,
				[]any{uuid.New().String(), uuid.New().String(), txn.String(), acct.String(), faucet.String(), player.String()}},
			{`INSERT INTO ledger_balance (account_id, balance) VALUES ($1, 100), ($2, -100)`, []any{acct.String(), faucet.String()}},
			{`INSERT INTO ledger_budget (id, player_id, currency, faucet, amount) VALUES ($1, $2, 'coin', 'match.default', 100)`,
				[]any{uuid.New().String(), player.String()}},
		} {
			if _, err := sdb.Exec(q.sql, q.args...); err != nil {
				t.Fatalf("%s: %v", q.sql, err)
			}
		}
	})
	// The erase runs on the schema without 00018, as the previous release's would. This release's
	// erase also names gift_campaign_recipient, which 00020 adds and the old schema lacks; an empty
	// stand-in lets the old-schema erase run, and it is dropped before the migrations recreate it.
	if _, err := db.Pool.Exec(ctx, `CREATE TABLE gift_campaign_recipient (campaign_id uuid, player_id uuid)`); err != nil {
		t.Fatalf("stand-in table: %v", err)
	}
	if _, err := db.EraseSubject(ctx, player); err != nil {
		t.Fatalf("erase on the old schema: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `DROP TABLE gift_campaign_recipient`); err != nil {
		t.Fatalf("drop the stand-in: %v", err)
	}
	testdb.WithLock(t, testdb.URL(t), func(sdb *sql.DB) {
		if err := testdb.Goose().Up(sdb, "."); err != nil {
			t.Fatalf("goose up: %v", err)
		}
	})
	var named, total int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE player_id = $1::uuid OR strpos(ref, $1::text) > 0)::int, count(*)::int
		FROM ledger_entry_by_player`, player.String()).Scan(&named, &total); err != nil {
		t.Fatalf("read the copies: %v", err)
	}
	if total != 2 || named != 0 {
		t.Errorf("backfilled %d entries, %d naming the erased player; want 2 and 0", total, named)
	}
	var budgets int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*)::int FROM ledger_budget_by_player`).Scan(&budgets); err != nil {
		t.Fatal(err)
	}
	if budgets != 0 {
		t.Errorf("backfilled %d budget rows of an erased player, want 0", budgets)
	}
	testdb.Truncate(t, db, ctx)
}
