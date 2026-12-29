// Retention sweeps (design/41-player-data-rights.md; README "Retention").
//
// Which rows age out, and which do not:
//
//   - idempotency: replay records, older than RetentionPolicy.Idempotency.
//   - ledger_budget and reward_budget: rolling-window rows, older than RetentionPolicy.Budgets,
//     and never younger than the longest window any configured ceiling or reward budget measures
//     (the rules in force decide that floor on every sweep).
//   - match_claim, match_report, and p2p_report of a settled match: older than
//     RetentionPolicy.MatchRecords.
//   - payment_notification: the record that a store's or processor's notification was applied,
//     older than RetentionPolicy.PaymentNotifications. It only has to outlive the senders' retries.
//   - payment_checkout that never completed: older than RetentionPolicy.OpenCheckouts.
//
// The ledger, the item journals, holdings, purchases (shop and store), rolls, entitlements, pity and progress are
// kept for the life of the deployment (or of the account): they are value records or game state a
// feature reads, and an erase anonymises or removes them (subject.go).
//
// Several copies of the economy run the same ticker; a session advisory lock on one connection
// makes one of them sweep and the others skip. Deletes run in bounded batches so a large backlog
// never holds a long lock.

package store

import (
	"context"
	"fmt"
	"time"
)

// RetentionLockKey is the advisory lock a sweep holds ("econret").
const RetentionLockKey int64 = 0x65636f6e726574

// retentionBatch is the most rows one delete statement removes.
const retentionBatch = 5000

// RetentionPolicy is how long each kind of row is kept. Zero keeps it.
type RetentionPolicy struct {
	Idempotency  time.Duration
	Budgets      time.Duration
	MatchRecords time.Duration
	// PaymentNotifications keeps the applied-notification records; OpenCheckouts keeps web
	// checkouts that never completed.
	PaymentNotifications time.Duration
	OpenCheckouts        time.Duration
	// BudgetFloor is the longest configured budget window; Budgets is raised to it.
	BudgetFloor time.Duration
}

// retentionTable is one sweep: a delete of at most $2 rows older than $1 seconds.
type retentionTable struct {
	name string
	keep func(RetentionPolicy) time.Duration
	sql  string
}

var retentionTables = []retentionTable{
	{"idempotency", func(p RetentionPolicy) time.Duration { return p.Idempotency }, `
		DELETE FROM idempotency WHERE ctid IN (
			SELECT ctid FROM idempotency WHERE created_at < now() - make_interval(secs => $1) LIMIT $2)`},
	{"ledger_budget", budgetKeep, `
		DELETE FROM ledger_budget WHERE id IN (
			SELECT id FROM ledger_budget WHERE granted_at < now() - make_interval(secs => $1) LIMIT $2)`},
	{"reward_budget", budgetKeep, `
		DELETE FROM reward_budget WHERE id IN (
			SELECT id FROM reward_budget WHERE at < now() - make_interval(secs => $1) LIMIT $2)`},
	{"match_claim", func(p RetentionPolicy) time.Duration { return p.MatchRecords }, `
		DELETE FROM match_claim WHERE ctid IN (
			SELECT ctid FROM match_claim WHERE created_at < now() - make_interval(secs => $1) LIMIT $2)`},
	{"match_report", func(p RetentionPolicy) time.Duration { return p.MatchRecords }, `
		DELETE FROM match_report WHERE ctid IN (
			SELECT ctid FROM match_report WHERE received_at < now() - make_interval(secs => $1) LIMIT $2)`},
	{"p2p_report", func(p RetentionPolicy) time.Duration { return p.MatchRecords }, `
		DELETE FROM p2p_report WHERE ctid IN (
			SELECT r.ctid FROM p2p_report r JOIN p2p_settlement s ON s.match_id = r.match_id
			WHERE r.received_at < now() - make_interval(secs => $1) LIMIT $2)`},
	{"payment_notification", func(p RetentionPolicy) time.Duration { return p.PaymentNotifications }, `
		DELETE FROM payment_notification WHERE ctid IN (
			SELECT ctid FROM payment_notification WHERE received_at < now() - make_interval(secs => $1) LIMIT $2)`},
	{"payment_checkout", func(p RetentionPolicy) time.Duration { return p.OpenCheckouts }, `
		DELETE FROM payment_checkout WHERE id IN (
			SELECT id FROM payment_checkout WHERE state <> 'completed' AND created_at < now() - make_interval(secs => $1) LIMIT $2)`},
	// The replay buffer (design/44 §5) is kept exactly as long as a replay may look back, whatever
	// the policy says: it exists only for replay.
	{"fact_report", func(RetentionPolicy) time.Duration { return ReplayMaxWindow }, `
		DELETE FROM fact_report WHERE ctid IN (
			SELECT ctid FROM fact_report WHERE received_at < now() - make_interval(secs => $1) LIMIT $2)`},
	// A hook run is also the recorded decision a retry of the same key reuses, so it is kept as
	// long as the key's replay record is.
	{"hook_run", func(p RetentionPolicy) time.Duration { return p.Idempotency }, `
		DELETE FROM hook_run WHERE id IN (
			SELECT id FROM hook_run WHERE created_at < now() - make_interval(secs => $1) LIMIT $2)`},
}

// budgetKeep is Budgets, raised to the longest configured window when it is shorter, so a window
// never loses a row it counts. Zero still keeps everything.
func budgetKeep(p RetentionPolicy) time.Duration {
	if p.Budgets == 0 {
		return 0
	}
	return max(p.Budgets, p.BudgetFloor)
}

// SweepRetention deletes what policy says has aged out. ran is false when another copy holds the
// lock, in which case nothing was read or deleted. deleted counts rows per table.
func (d *DB) SweepRetention(ctx context.Context, policy RetentionPolicy) (deleted map[string]int64, ran bool, err error) {
	// The lock is transaction-scoped, in a transaction of its own that only holds it, so it is
	// released with that transaction (and by Postgres when a killed copy's connection closes)
	// and works unchanged behind a transaction pooler, where a session lock and its unlock could
	// land on different server connections (design/46 §2.2). The work itself runs on other pool
	// connections, one batch per statement, as before.
	lock, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("retention: begin: %w", err)
	}
	defer func() { _ = lock.Rollback(context.WithoutCancel(ctx)) }()
	var locked bool
	if err := lock.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, RetentionLockKey).Scan(&locked); err != nil {
		return nil, false, fmt.Errorf("retention: lock: %w", err)
	}
	if !locked {
		return nil, false, nil
	}

	deleted = map[string]int64{}
	for _, t := range retentionTables {
		keep := t.keep(policy)
		if keep <= 0 {
			continue
		}
		for {
			tag, err := d.Pool.Exec(ctx, t.sql, keep.Seconds(), retentionBatch)
			if err != nil {
				return deleted, true, fmt.Errorf("retention: %s: %w", t.name, err)
			}
			deleted[t.name] += tag.RowsAffected()
			if tag.RowsAffected() < retentionBatch {
				break
			}
		}
	}
	return deleted, true, nil
}
