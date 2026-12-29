// Retention (design/41-player-data-rights.md §6): how long the Matchmaker keeps the rows that
// name a player or a party, and the sweep that removes older ones.
//
//   - match, match_group, match_player: a formed match that ended or was abandoned, kept for
//     MATCHMAKER_RETENTION_MATCHES after it ended (chat's match channel and a host's replay
//     upload read its roster after the end, both within hours). A live match is never swept.
//   - queue_entry: a finished entry (matched and ended, cancelled, failed) that no kept match
//     still points at, kept for MATCHMAKER_RETENTION_QUEUE_ENTRIES after it finished.
//   - match_record, match_record_player: a registered match whose claim Economy holds, kept for
//     MATCHMAKER_RETENTION_MATCH_RECORDS after it ended, and one that never ended, for the same
//     period after it was registered. A match that ended and is not yet claimed is never swept:
//     the claim is owed.
//
// Zero keeps a table's rows. Several copies run the sweep; TryExclusive's advisory lock lets one
// of them sweep at a time, and each statement removes at most retentionBatch rows a pass.
package store

import (
	"context"
	"fmt"
	"time"
)

// RetentionLockKey is the advisory lock one retention pass holds. It is "mmretain" in ASCII,
// distinct from RepairLockKey.
const RetentionLockKey int64 = 0x6d6d72657461696e

const retentionBatch = 1000

// Retention is the three periods. Zero keeps.
type Retention struct {
	Matches      time.Duration // MATCHMAKER_RETENTION_MATCHES
	QueueEntries time.Duration // MATCHMAKER_RETENTION_QUEUE_ENTRIES
	MatchRecords time.Duration // MATCHMAKER_RETENTION_MATCH_RECORDS
}

// SweepRetention runs one pass. ran is false when another copy holds the lock.
func (d *DB) SweepRetention(ctx context.Context, r Retention, now time.Time) (removed map[string]int64, ran bool, err error) {
	removed = map[string]int64{}
	var sweepErr error
	ran, err = d.TryExclusive(ctx, RetentionLockKey, func(ctx context.Context) {
		steps := []struct {
			name string
			keep time.Duration
			sql  string
		}{
			// match_group and match_player go with their match (ON DELETE CASCADE).
			{"match", r.Matches, `DELETE FROM match WHERE match_id IN (
				SELECT match_id FROM match WHERE status IN ('ended', 'abandoned')
				   AND COALESCE(ended_at, created_at) < $1 LIMIT $2)`},
			{"queue_entry", r.QueueEntries, `DELETE FROM queue_entry WHERE entry_id IN (
				SELECT q.entry_id FROM queue_entry q
				 WHERE q.status IN ('ended', 'cancelled', 'failed')
				   AND COALESCE(q.ended_at, q.enqueued_at) < $1
				   AND NOT EXISTS (SELECT 1 FROM match_group g WHERE g.queue_entry_id = q.entry_id)
				 LIMIT $2)`},
			// match_record_player goes with its record (ON DELETE CASCADE).
			{"match_record", r.MatchRecords, `DELETE FROM match_record WHERE match_id IN (
				SELECT match_id FROM match_record
				 WHERE (claimed_at IS NOT NULL AND ended_at < $1)
				    OR (ended_at IS NULL AND registered_at < $1)
				 LIMIT $2)`},
		}
		for _, s := range steps {
			if s.keep <= 0 {
				continue
			}
			tag, err := d.Pool.Exec(ctx, s.sql, now.Add(-s.keep), retentionBatch)
			if err != nil {
				sweepErr = fmt.Errorf("retention: %s: %w", s.name, err)
				return
			}
			removed[s.name] = tag.RowsAffected()
		}
	})
	if err != nil {
		return nil, false, err
	}
	return removed, ran, sweepErr
}
