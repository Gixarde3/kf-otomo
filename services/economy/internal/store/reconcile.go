package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"uuid"
)

// Imbalance is one account whose cached balance disagrees with its entries — the one thing
// this schema cannot constrain, and therefore the thing that has to be checked.
type Imbalance struct {
	AccountID uuid.UUID `json:"account_id"`
	// PlayerID is the player who owns the account: ledger_account.owner_id when owner_kind is
	// 'player'. A system account (faucet, sink, escrow) is owned by no player, so it is null.
	PlayerID  *uuid.UUID `json:"player_id"`
	OwnerKind string     `json:"owner_kind"`
	Currency  string     `json:"currency"`
	Cached    int64      `json:"cached"`  // ledger_balance.balance
	Entries   int64      `json:"entries"` // sum(ledger_entry.delta); 0 when the cache row is missing
	Reason    string     `json:"reason"`
}

// Reconcile compares every account's cache with the sum of its entries and returns the ones
// that disagree. An empty result is the healthy answer.
//
// An account with no cache row is reported too: it would read as a zero balance through the
// wallet query while its entries say otherwise, which is corruption that a comparison of two
// present numbers would miss.
//
// This is a read: it repairs nothing. The repair is a decision for an operator (or EC-B8's
// admin route), because the two candidate truths — the journal, or the cache — are not
// equivalent when one of them is broken.
func (d *DB) Reconcile(ctx context.Context) ([]Imbalance, error) {
	report, err := d.ReconcileReport(ctx)
	return report.Imbalances, err
}

// Report is one reconciliation pass: how many accounts were compared and which disagreed.
type Report struct {
	Checked    int64
	Imbalances []Imbalance
}

// ReconcileReport is Reconcile plus the number of accounts it compared, which the reconciler
// publishes so "zero drift" can be told from "checked nothing". Both numbers come from one
// repeatable-read snapshot, so a grant landing mid-pass cannot make them disagree.
func (d *DB) ReconcileReport(ctx context.Context) (Report, error) {
	tx, err := d.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Report{}, fmt.Errorf("reconcile: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var report Report
	if err := tx.QueryRow(ctx, `SELECT count(*)::bigint FROM ledger_account`).Scan(&report.Checked); err != nil {
		return Report{}, fmt.Errorf("reconcile: count accounts: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT a.id::text, CASE WHEN a.owner_kind = 'player' THEN a.owner_id::text END,
		       a.owner_kind, a.currency,
		       COALESCE(b.balance, 0)::bigint, COALESCE(SUM(e.delta), 0)::bigint,
		       (b.account_id IS NULL) AS missing
		FROM ledger_account a
		LEFT JOIN ledger_balance b ON b.account_id = a.id
		LEFT JOIN ledger_entry_by_player e ON e.account_id = a.id
		GROUP BY a.id, a.owner_kind, a.owner_id, a.currency, b.account_id, b.balance
		HAVING b.account_id IS NULL OR b.balance <> COALESCE(SUM(e.delta), 0)
		ORDER BY a.id`)
	if err != nil {
		return Report{}, fmt.Errorf("reconcile: %w", err)
	}
	defer rows.Close()

	var out []Imbalance
	for rows.Next() {
		var id string
		var owner *string
		var im Imbalance
		var missing bool
		if err := rows.Scan(&id, &owner, &im.OwnerKind, &im.Currency, &im.Cached, &im.Entries, &missing); err != nil {
			return Report{}, fmt.Errorf("scan imbalance: %w", err)
		}
		parsed, err := uuid.Parse(id)
		if err != nil {
			return Report{}, fmt.Errorf("parse account id %q: %w", id, err)
		}
		im.AccountID = parsed
		if owner != nil {
			pid, err := uuid.Parse(*owner)
			if err != nil {
				return Report{}, fmt.Errorf("parse owner id %q: %w", *owner, err)
			}
			im.PlayerID = &pid
		}
		im.Reason = "cached balance does not equal the sum of entries"
		if missing {
			im.Reason = "account has no cached balance row"
		}
		out = append(out, im)
	}
	if err := rows.Err(); err != nil {
		return Report{}, fmt.Errorf("reconcile: %w", err)
	}
	report.Imbalances = out
	return report, nil
}

// EntryTotal is the sum of every delta an account has ever been paid, which is what its
// cached balance must equal. It is exported for the tests and for a future admin route that
// shows an operator both numbers side by side.
func (d *DB) EntryTotal(ctx context.Context, accountID uuid.UUID) (int64, error) {
	var total int64
	if err := d.Pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(delta), 0)::bigint FROM ledger_entry_by_player WHERE account_id = $1::uuid`,
		accountID.String()).Scan(&total); err != nil {
		return 0, fmt.Errorf("sum entries: %w", err)
	}
	return total, nil
}
