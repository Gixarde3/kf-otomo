// Handing out snapshot revisions (02-ops-gates R6).

package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RevisionLockKey is the transaction-scoped advisory lock every revision is taken under,
// "opsrevis" in ASCII. Without it two writers of different rows (the maintenance record
// and the update gate, say) could both find the sequence below the stored floor and both
// move it to the same value, and two policies would share one revision.
const RevisionLockKey int64 = 0x6f70737265766973

// revisionFloorSQL is the greatest revision anything has seen: every row that carries a
// revision, and every revision an enforcer said it held. The sequence alone is not enough.
// A row written by hand, or a database restored from a backup taken before the sequence's
// last move, can carry a revision the sequence has not reached, and an enforcer refuses a
// snapshot below the one it holds (design/25-ops-gates.md §8). The enforcer record counts
// too, because the row an enforcer's revision came from may since have been overwritten
// with a lower one, and the next revision must still be above what the enforcers hold or
// they keep refusing it.
const revisionFloorSQL = `SELECT GREATEST(
	    (SELECT max(revision) FROM ops_maintenance),
	    (SELECT max(revision) FROM ops_update_gate),
	    (SELECT max(revision) FROM ops_update_cache),
	    (SELECT max(held_revision) FROM ops_enforcer_seen),
	    0)`

// nextRevision takes the next snapshot revision inside tx: the sequence's next value,
// or, when that is not above the floor, one past the floor, with the sequence moved there
// so the values after it keep climbing. It holds RevisionLockKey until tx ends, so the
// revisions of concurrent writers are distinct and ordered by commit.
//
// The lock is taken in a statement of its own, before the floor is read: under read
// committed each statement reads the database as it is when the statement starts, so a
// writer that waited for the lock sees the revision the previous holder committed.
func nextRevision(ctx context.Context, tx pgx.Tx) (int64, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, RevisionLockKey); err != nil {
		return 0, fmt.Errorf("next revision: lock: %w", err)
	}
	var next int64
	err := tx.QueryRow(ctx, `
		WITH n AS (SELECT nextval('ops_snapshot_revision') AS v),
		     f AS (`+revisionFloorSQL+` AS v)
		SELECT CASE WHEN n.v > f.v THEN n.v ELSE setval('ops_snapshot_revision', f.v + 1) END
		  FROM n, f`).Scan(&next)
	if err != nil {
		return 0, fmt.Errorf("next revision: %w", err)
	}
	return next, nil
}

// RevisionAdvance is what AdvanceRevision found.
type RevisionAdvance struct {
	// Next is the revision the sequence would have handed out next.
	Next int64
	// Floor is the greatest revision stored or held by an enforcer.
	Floor int64
	// Advanced is true when Next was not above Floor and the sequence was moved, so the
	// next revision is Floor + 1.
	Advanced bool
}

// AdvanceRevision moves ops_snapshot_revision past every revision stored or held, so a
// sequence left behind by a hand-written row or a restore is corrected when ops starts
// rather than at the next save. nextRevision would correct it at the save anyway; doing
// it at boot as well is what lets ops say so in its log before anyone saves.
func (d *DB) AdvanceRevision(ctx context.Context) (RevisionAdvance, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return RevisionAdvance{}, fmt.Errorf("advance revision: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, RevisionLockKey); err != nil {
		return RevisionAdvance{}, fmt.Errorf("advance revision: lock: %w", err)
	}
	var a RevisionAdvance
	var last int64
	var called bool
	if err := tx.QueryRow(ctx, `SELECT last_value, is_called FROM ops_snapshot_revision`).Scan(&last, &called); err != nil {
		return RevisionAdvance{}, fmt.Errorf("advance revision: read the sequence: %w", err)
	}
	a.Next = last
	if called {
		a.Next = last + 1
	}
	if err := tx.QueryRow(ctx, revisionFloorSQL).Scan(&a.Floor); err != nil {
		return RevisionAdvance{}, fmt.Errorf("advance revision: read the floor: %w", err)
	}
	if a.Next > a.Floor {
		return a, nil
	}
	if _, err := tx.Exec(ctx, `SELECT setval('ops_snapshot_revision', $1, true)`, a.Floor); err != nil {
		return RevisionAdvance{}, fmt.Errorf("advance revision: move the sequence: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return RevisionAdvance{}, fmt.Errorf("advance revision: commit: %w", err)
	}
	a.Advanced = true
	return a, nil
}
