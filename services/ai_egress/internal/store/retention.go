package store

import (
	"context"
	"fmt"
	"time"
)

// Retention (design/41 §6). The usage record and the daily budget rows are the only rows here
// that name a person: a team-key call's caller is a staff member. Both are swept after the
// configured period. A transaction-scoped advisory lock lets one copy sweep at a time, and each
// statement is bounded so a backlog is worked off over several passes.

// RetentionLockKey is the advisory lock the sweep holds ("aiegress" as a number).
const RetentionLockKey int64 = 0x6169656772657373

// retentionBatch bounds what one statement removes per pass.
const retentionBatch = 1000

// SweepRetention removes usage rows and budget days older than keep at now. ran is false when
// another copy holds the lock; keep 0 removes nothing.
func (d *DB) SweepRetention(ctx context.Context, keep time.Duration, now time.Time) (removed map[string]int64, ran bool, err error) {
	if keep <= 0 {
		return map[string]int64{}, true, nil
	}
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("store: retention: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, RetentionLockKey).Scan(&locked); err != nil {
		return nil, false, fmt.Errorf("store: retention: lock: %w", err)
	}
	if !locked {
		return nil, false, nil
	}
	cutoff := now.Add(-keep)
	removed = map[string]int64{}
	for _, s := range []struct{ name, sql string }{
		{"ai_usage", `DELETE FROM ai_usage WHERE id IN (SELECT id FROM ai_usage WHERE at < $1 ORDER BY id LIMIT $2)`},
		{"ai_budget_daily", `DELETE FROM ai_budget_daily WHERE ctid IN (
			SELECT ctid FROM ai_budget_daily WHERE day < $1::date LIMIT $2)`},
	} {
		tag, err := tx.Exec(ctx, s.sql, cutoff, retentionBatch)
		if err != nil {
			return nil, true, fmt.Errorf("store: retention: %s: %w", s.name, err)
		}
		removed[s.name] = tag.RowsAffected()
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, true, fmt.Errorf("store: retention: commit: %w", err)
	}
	return removed, true, nil
}
