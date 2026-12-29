package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrMatchInProgress is returned when a party's live entry is claimed: a formation has taken it
// and is reserving a server for the match it belongs to. Cancelling then would abandon a match
// that is already being placed for the other parties in it, so the cancel is refused and the
// client polls again — a moment later the party is either matched (ErrAlreadyMatched) or back in
// the queue and cancellable.
var ErrMatchInProgress = errors.New("the party is being matched")

// CancelResult is what Cancel answers: the entry the party no longer has, and whether this call
// is what cancelled it. Cancelled is false on a repeat of a cancel that already happened, which
// is the idempotent case: the caller learns the party is out of the queue, and that it was not
// this request that did it.
type CancelResult struct {
	Entry     Entry
	Cancelled bool
}

// Cancel withdraws the party's live queue entry (design/19 MM-5: "cancel, leader, withdraws the
// queue entry"). It is idempotent: a party whose entry is already cancelled answers that entry
// with Cancelled false rather than an error, so a client retrying its own cancel is not told it
// did something wrong.
//
// # The race with formation
//
// The live entry is read FOR UPDATE in the same transaction that cancels it, so the two
// directions of the race have one answer each:
//
//   - A formation that has not claimed the entry yet waits for this transaction's lock and then
//     finds no queued row: the party is cancelled and no match is written for it.
//   - A formation that claimed the entry first is seen as `claimed`, and the cancel is refused
//     with ErrMatchInProgress rather than pulling a party out of a match that is being placed.
//   - A formation that has written its match is seen as `matched`, and the cancel is refused with
//     ErrAlreadyMatched — the party is told it is in a match rather than silently cancelled.
//
// A party that has never queued has nothing to withdraw and is ErrNotFound.
func (d *DB) Cancel(ctx context.Context, partyID string) (CancelResult, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return CancelResult{}, fmt.Errorf("cancel party %s: begin: %w", partyID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	e, err := scanEntry(tx.QueryRow(ctx, `
		SELECT `+entryColumns+` FROM queue_entry
		WHERE party_id = $1 AND status IN ('queued','claimed','matched')
		FOR UPDATE`, partyID))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Nothing live: either the party never queued, or its last entry is already cancelled and
		// this is a repeat. The last entry is what tells the two apart.
		last, err := scanEntry(tx.QueryRow(ctx, `
			SELECT `+entryColumns+` FROM queue_entry
			WHERE party_id = $1 ORDER BY enqueued_at DESC, entry_id DESC LIMIT 1`, partyID))
		if errors.Is(err, pgx.ErrNoRows) {
			return CancelResult{}, fmt.Errorf("party %s has never queued: %w", partyID, ErrNotFound)
		}
		if err != nil {
			return CancelResult{}, fmt.Errorf("cancel party %s: read its last entry: %w", partyID, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return CancelResult{}, fmt.Errorf("cancel party %s: commit: %w", partyID, err)
		}
		if last.Status != StatusCancelled {
			return CancelResult{}, fmt.Errorf("party %s's last entry is %s: %w", partyID, last.Status, ErrNotFound)
		}
		return CancelResult{Entry: last}, nil
	case err != nil:
		return CancelResult{}, fmt.Errorf("cancel party %s: read the live entry: %w", partyID, err)
	}

	switch e.Status {
	case StatusMatched:
		return CancelResult{}, fmt.Errorf("%w: party %s", ErrAlreadyMatched, partyID)
	case StatusClaimed:
		return CancelResult{}, fmt.Errorf("%w: party %s", ErrMatchInProgress, partyID)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE queue_entry SET status = 'cancelled'
		WHERE entry_id = $1::uuid AND status = 'queued'`, e.EntryID); err != nil {
		return CancelResult{}, fmt.Errorf("cancel party %s: withdraw entry %s: %w", partyID, e.EntryID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CancelResult{}, fmt.Errorf("cancel party %s: commit: %w", partyID, err)
	}
	e.Status = StatusCancelled
	return CancelResult{Entry: e, Cancelled: true}, nil
}

// MatchInfo is what a client needs to connect to the match its party is in (design/19 MM-5): the
// match id, the status, and the Allocator's descriptor read from `match.descriptor` byte for
// byte. It carries nothing about the other players — a client is told where to connect, never who
// it meets.
type MatchInfo struct {
	MatchID    string
	Status     string
	Transport  string
	Region     string
	Descriptor json.RawMessage
}

// PartyState is a party's place in the queue: no entry (idle), a queued entry with its position
// and wait, or a matched entry with its match. It is a read: it writes nothing and changes no
// state, which is what makes polling it cheap.
type PartyState struct {
	// Entry is the party's live queue entry, zero when the party holds none.
	Entry Entry
	// Position is the entry's place in its lane, 1 for the party that has waited longest. It is
	// 0 for a claimed entry: a party that is being matched no longer has a place in the order.
	Position int
	// Waited is how long the entry has been queued.
	Waited time.Duration
	// Match is set when the party's entry is matched. A matched entry whose match row cannot be
	// read is an error rather than an idle answer: the two are written in one transaction.
	Match *MatchInfo
}

// Idle reports whether the party holds no live queue entry.
func (p PartyState) Idle() bool { return p.Entry.EntryID == "" }

// PartyState reads the party's live entry, its position in the lane and, when it is matched, the
// match and descriptor written by formation. A party with no live entry is idle, not an error:
// every player is idle most of the time, and a poll that had to interpret a 404 would be a worse
// contract than one that answers `idle`.
func (d *DB) PartyState(ctx context.Context, partyID string) (PartyState, error) {
	e, err := d.LiveEntry(ctx, partyID)
	if errors.Is(err, ErrNotFound) {
		return PartyState{}, nil
	}
	if err != nil {
		return PartyState{}, err
	}

	state := PartyState{Entry: e, Waited: time.Since(e.EnqueuedAt)}
	if state.Waited < 0 {
		state.Waited = 0
	}
	if e.Status == StatusQueued {
		if state.Position, err = d.queuePosition(ctx, e); err != nil {
			return PartyState{}, err
		}
	}
	if e.Status == StatusMatched {
		m, err := d.matchForParty(ctx, partyID)
		if err != nil {
			return PartyState{}, err
		}
		state.Match = &m
	}
	return state, nil
}

// queuePosition counts the lane's queued entries up to and including e, in FIFO order. The
// ordering is the one formation claims in (enqueued_at, then entry_id), so the position a client
// is shown is the position the queue actually has rather than an approximation of it.
func (d *DB) queuePosition(ctx context.Context, e Entry) (int, error) {
	var n int
	if err := d.Pool.QueryRow(ctx, `
		SELECT count(*) FROM queue_entry
		WHERE pool_id = $1 AND settings_key = $2 AND status = 'queued'
		  AND (enqueued_at, entry_id) <= ($3, $4::uuid)`,
		e.PoolID, e.SettingsKey, e.EnqueuedAt, e.EntryID).Scan(&n); err != nil {
		return 0, fmt.Errorf("read the position of entry %s: %w", e.EntryID, err)
	}
	return n, nil
}

// matchForParty reads the match a party's entry is matched into. The descriptor is selected as
// text and handed back as JSON: it is a jsonb column, and a []byte scan of it would be the
// argument's bytes rather than the object's.
func (d *DB) matchForParty(ctx context.Context, partyID string) (MatchInfo, error) {
	var m MatchInfo
	var descriptor string
	err := d.Pool.QueryRow(ctx, `
		SELECT m.match_id::text, m.status, m.transport, m.region, COALESCE(m.descriptor::text, '')
		FROM queue_entry e
		JOIN match m ON m.match_id = e.match_id
		WHERE e.party_id = $1 AND e.status = 'matched'`, partyID).
		Scan(&m.MatchID, &m.Status, &m.Transport, &m.Region, &descriptor)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return MatchInfo{}, fmt.Errorf("party %s is matched and its match cannot be read: %w", partyID, ErrNotFound)
	case err != nil:
		return MatchInfo{}, fmt.Errorf("read the match of party %s: %w", partyID, err)
	}
	if descriptor != "" {
		m.Descriptor = json.RawMessage(descriptor)
	}
	return m, nil
}
