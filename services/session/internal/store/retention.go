// Retention (design/41-player-data-rights.md §6): how long each Session table that holds
// player data keeps it, and the sweep that enforces the time-based ones.
//
// Most of Session is a player's current state (profile, friends, blocks, follows, loadout,
// rank, display, age) and lives as long as the account: an erasure removes it, a timer does
// not. Party invitations expire on their own and the minute sweep in session.go deletes them;
// a party member offline too long is removed by internal/reaper. What is left is history,
// and that is what this sweep ages out:
//
//   - player_rank_award and player_ext_write are idempotency keys: they stop a retried match
//     result from paying twice. A retry months later is not a retry.
//   - experiment_exposure is when a player saw an experiment's variant (design/37 §11.1). The
//     metrics job reads it until nine days after an experiment ends; past
//     SESSION_RETENTION_EXPERIMENT_EXPOSURES the rows go, so the period must outlast the longest
//     experiment. The daily aggregates name no player and are not swept.
//   - audit_log is the staff record; kept unless a deployment sets a period.
//   - data_request: an export's bundle is cleared when it expires, a failed export's
//     finished sections are cut down to their size once a bundle's lifetime has passed, and
//     finished requests are deleted after SESSION_RETENTION_DATA_REQUESTS.
//
// Several copies of Session run the sweep; a transaction-scoped advisory lock lets one of
// them sweep at a time and the others skip, and each statement is bounded so a backlog is
// worked off over several passes rather than in one long transaction.
package store

import (
	"context"
	"fmt"
	"time"
)

// RetentionLockKey is the advisory lock the retention sweep holds. It differs from every
// other service's key, though each service has its own database anyway.
const RetentionLockKey int64 = 0x5E55_0041

// retentionBatch bounds what one statement removes per pass.
const retentionBatch = 1000

// Retention is the time-based periods. Zero keeps the table's rows.
type Retention struct {
	RankAwards      time.Duration // SESSION_RETENTION_RANK_AWARDS
	ExtWrites       time.Duration // SESSION_RETENTION_EXT_WRITES
	AuditLog        time.Duration // SESSION_RETENTION_AUDIT_LOG
	DataRequests    time.Duration // SESSION_RETENTION_DATA_REQUESTS
	Exposures       time.Duration // SESSION_RETENTION_EXPERIMENT_EXPOSURES
	FailedExportTTL time.Duration // SESSION_DATA_BUNDLE_TTL: a failed export's sections, like a bundle
}

// SweepRetention runs one pass. ran is false when another copy holds the lock, in which case
// nothing was done. removed counts rows per table.
func (d *DB) SweepRetention(ctx context.Context, r Retention, now time.Time) (removed map[string]int64, ran bool, err error) {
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

	removed = map[string]int64{}
	type step struct {
		name string
		keep time.Duration
		sql  string
	}
	steps := []step{
		{"player_rank_award", r.RankAwards, `DELETE FROM player_rank_award WHERE ctid IN (
			SELECT ctid FROM player_rank_award WHERE created_at < $1 LIMIT $2)`},
		{"player_ext_write", r.ExtWrites, `DELETE FROM player_ext_write WHERE ctid IN (
			SELECT ctid FROM player_ext_write WHERE created_at < $1 LIMIT $2)`},
		{"experiment_exposure", r.Exposures, `DELETE FROM experiment_exposure WHERE ctid IN (
			SELECT ctid FROM experiment_exposure WHERE first_seen_at < $1 LIMIT $2)`},
		{"audit_log", r.AuditLog, `DELETE FROM audit_log WHERE id IN (
			SELECT id FROM audit_log WHERE at < $1 ORDER BY id LIMIT $2)`},
		{"data_request", r.DataRequests, `DELETE FROM data_request WHERE id IN (
			SELECT id FROM data_request WHERE state IN ('done', 'failed', 'cancelled') AND finished_at < $1 LIMIT $2)`},
		// The two below always run: an expired bundle is cleared whatever the record's period.
		{"data_request.bundle", time.Nanosecond, `UPDATE data_request SET bundle = NULL, updated_at = now()
			WHERE id IN (SELECT id FROM data_request WHERE bundle IS NOT NULL AND bundle_expires_at <= $1 LIMIT $2)`},
		{"data_request_step.outcome", r.FailedExportTTL, `UPDATE data_request_step s
			SET outcome = jsonb_build_object('exported_bytes', octet_length(s.outcome::text))
			FROM data_request q
			WHERE s.request_id = q.id AND s.state = 'done' AND s.outcome IS NOT NULL
			  AND NOT (s.outcome ? 'exported_bytes')
			  AND q.id IN (SELECT id FROM data_request WHERE kind = 'export' AND state IN ('failed', 'cancelled')
			               AND finished_at < $1 LIMIT $2)`},
	}
	for _, s := range steps {
		if s.keep <= 0 {
			continue
		}
		tag, err := tx.Exec(ctx, s.sql, now.Add(-s.keep), retentionBatch)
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
