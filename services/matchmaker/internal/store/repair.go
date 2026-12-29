package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The repair pass's half of the store (03-matchmaker §9, R20; design/19 MM-6). Two questions
// are kept here as rows, so a crash between asking and acting loses neither:
//
//   - Did a formation that did not write its match leave a server reserved? Its match id is in
//     reservation_check, written in the same statement that returned its parties to the queue.
//   - Is an active match's server still up? Its repair_checked_at says when it was last asked.
//
// The answers come from the Allocator; what to do with them is the repair package's business.

// ReservationCheck is one formation the repair pass owes the Allocator a question about.
type ReservationCheck struct {
	MatchID  string
	Attempts int
	// Formed is true when a match with this id was written and is active after all. Its server is
	// the one the match is played on, so the check is settled without releasing anything.
	Formed bool
}

// ActiveMatch is an active match as the repair pass checks it: the allocation it is played on,
// and the pool it was formed in.
type ActiveMatch struct {
	MatchID      string
	AllocationID string
	PoolID       string
}

// releaseClaimForCheckSQL returns one formation's claim to the queue and records its match for a
// reservation check, in one statement: either both happen or neither does.
const releaseClaimForCheckSQL = `
	WITH released AS (
		UPDATE queue_entry
		SET status = 'queued', claim_match_id = NULL, claim_expires_at = NULL
		WHERE status = 'claimed' AND claim_match_id = $1::uuid
		RETURNING entry_id
	), recorded AS (
		INSERT INTO reservation_check (match_id) VALUES ($1::uuid)
		ON CONFLICT (match_id) DO NOTHING
	)
	SELECT count(*) FROM released`

// releaseExpiredSQL returns every expired claim matching the extra condition to the queue and
// records each claim's match once for a reservation check. The match ids are read before the
// update clears them, from the same locked rows the update then changes.
const releaseExpiredSQL = `
	WITH expired AS (
		SELECT entry_id, claim_match_id FROM queue_entry
		WHERE status = 'claimed' AND claim_expires_at <= now() %s
		FOR UPDATE
	), released AS (
		UPDATE queue_entry q
		SET status = 'queued', claim_match_id = NULL, claim_expires_at = NULL
		FROM expired e
		WHERE q.entry_id = e.entry_id
		RETURNING e.claim_match_id
	), recorded AS (
		INSERT INTO reservation_check (match_id)
		SELECT DISTINCT claim_match_id FROM released
		ON CONFLICT (match_id) DO NOTHING
	)
	SELECT count(*) FROM released`

// ReleaseClaimForCheck returns a formation's parties to the queue, as ReleaseClaim does, and
// records the match for a reservation check in the same statement. It is for an attempt that
// asked the Allocator for a server and cannot be sure none is held for it now: the answer was
// lost, or a reservation was made and handing it back may have failed.
func (d *DB) ReleaseClaimForCheck(ctx context.Context, matchID string) (int, error) {
	var n int
	if err := d.Pool.QueryRow(ctx, releaseClaimForCheckSQL, matchID).Scan(&n); err != nil {
		return 0, fmt.Errorf("release the claim for match %s and record a reservation check: %w", matchID, err)
	}
	return n, nil
}

// WithdrawClaimed takes one entry out of the queue for good while matchID's claim holds it: the
// entry is cancelled and its party holds no live entry. It is for a party Session no longer has
// (a staff force-disband while it was queued, #199), which no later pass could ever match. An
// entry no longer held by that claim is left alone.
func (d *DB) WithdrawClaimed(ctx context.Context, entryID, matchID string) error {
	if _, err := d.Pool.Exec(ctx, `
		UPDATE queue_entry
		SET status = 'cancelled', claim_match_id = NULL, claim_expires_at = NULL,
		    ended_at = now(), end_reason = 'cancelled'
		WHERE entry_id = $1::uuid AND status = 'claimed' AND claim_match_id = $2::uuid`,
		entryID, matchID); err != nil {
		return fmt.Errorf("withdraw entry %s: %w", entryID, err)
	}
	return nil
}

// DueReservationChecks lists up to limit checks whose time has come, oldest first.
func (d *DB) DueReservationChecks(ctx context.Context, limit int) ([]ReservationCheck, error) {
	if limit < 1 {
		limit = 1
	}
	rows, err := d.Pool.Query(ctx, `
		SELECT c.match_id::text, c.attempts,
		       EXISTS (SELECT 1 FROM match m WHERE m.match_id = c.match_id AND m.status = 'active')
		FROM reservation_check c
		WHERE c.next_at <= now()
		ORDER BY c.next_at, c.match_id
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list the due reservation checks: %w", err)
	}
	checks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ReservationCheck, error) {
		var c ReservationCheck
		err := row.Scan(&c.MatchID, &c.Attempts, &c.Formed)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("list the due reservation checks: %w", err)
	}
	return checks, nil
}

// DeferReservationCheck puts a check off for delay and counts the attempt: the Allocator could
// not be asked, or answered something this pass cannot act on yet.
func (d *DB) DeferReservationCheck(ctx context.Context, matchID string, delay time.Duration) error {
	if _, err := d.Pool.Exec(ctx, `
		UPDATE reservation_check
		SET attempts = attempts + 1, next_at = now() + make_interval(secs => $2)
		WHERE match_id = $1::uuid`, matchID, delay.Seconds()); err != nil {
		return fmt.Errorf("defer the reservation check of match %s: %w", matchID, err)
	}
	return nil
}

// ResolveReservationCheck removes a check whose question has been answered.
func (d *DB) ResolveReservationCheck(ctx context.Context, matchID string) error {
	if _, err := d.Pool.Exec(ctx, `DELETE FROM reservation_check WHERE match_id = $1::uuid`, matchID); err != nil {
		return fmt.Errorf("resolve the reservation check of match %s: %w", matchID, err)
	}
	return nil
}

// ActiveMatchesToCheck lists up to limit active matches that have been running for at least
// minAge, the least recently checked first and never-checked before any. A match younger than
// minAge is left alone: its end, if it has one, is still on its way as a callback.
func (d *DB) ActiveMatchesToCheck(ctx context.Context, minAge time.Duration, limit int) ([]ActiveMatch, error) {
	if limit < 1 {
		limit = 1
	}
	rows, err := d.Pool.Query(ctx, `
		SELECT match_id::text, allocation_id::text, pool_id FROM match
		WHERE status = 'active' AND coalesce(reserved_at, created_at) <= now() - make_interval(secs => $1)
		ORDER BY repair_checked_at NULLS FIRST, created_at, match_id
		LIMIT $2`, minAge.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("list the active matches to check: %w", err)
	}
	matches, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ActiveMatch, error) {
		var m ActiveMatch
		err := row.Scan(&m.MatchID, &m.AllocationID, &m.PoolID)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("list the active matches to check: %w", err)
	}
	return matches, nil
}

// MarkMatchChecked records that the repair pass asked about a match now, which sends it to the
// back of ActiveMatchesToCheck.
func (d *DB) MarkMatchChecked(ctx context.Context, matchID string) error {
	if _, err := d.Pool.Exec(ctx, `UPDATE match SET repair_checked_at = now() WHERE match_id = $1::uuid`, matchID); err != nil {
		return fmt.Errorf("mark match %s checked: %w", matchID, err)
	}
	return nil
}
