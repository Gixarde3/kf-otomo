package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The Matchmaker's view of a party and its state changes
// (design/19 MS-1, MS-3). The Matchmaker owns
// the queue and the match; Session owns membership and projects the party's state, so
// every change here is the Matchmaker asking, never Session deciding.

// StateConflictError is a transition whose from is not the party's state now (03 §7.3:
// 409 state_conflict with the current state). The Matchmaker treats it as "someone else
// already moved this party" and does not retry.
type StateConflictError struct{ Current string }

func (e *StateConflictError) Error() string {
	return fmt.Sprintf("store: the party is %s", e.Current)
}

// ErrInvalidTransition is a from/to pair the matchmaking state machine does not have, or
// a move to matched without its match.
var ErrInvalidTransition = errors.New("store: not a matchmaking transition")

// transitions are the four moves of 03 §6.2 and MS-3.
var transitions = map[[2]string]bool{
	{StateForming, StateQueued}:  true, // enqueue
	{StateQueued, StateMatched}:  true, // match found
	{StateQueued, StateForming}:  true, // cancel, timeout, or a queue entry the repair pass found dead
	{StateMatched, StateForming}: true, // match over
}

// Transition is one Matchmaker request.
type Transition struct {
	From, To string
	// Revision, when set, must be the party's revision (03 R5); the enqueue carries it.
	Revision *int
	// MatchID and Placement are required for a move to matched and refused otherwise.
	MatchID   string
	Placement json.RawMessage
}

// PartyByID reads a party for the Matchmaker (MS-1).
func (d *DB) PartyByID(ctx context.Context, partyID string) (*Party, error) {
	p, err := loadParty(ctx, d.Pool, partyID, false)
	if errors.Is(err, ErrNotInParty) {
		return nil, ErrPartyNotFound
	}
	return p, err
}

// Roster is a party's membership as a match needs it: who leads, which players are in it,
// and the revision the read was taken at (design/19 §3: Session owns membership, so this is
// the only place a match can learn who its players are).
//
// Players is ordered the way GET /party orders its members — longest-standing first, ties
// by player id — so a party's roster is the same from one read to the next and agrees with
// what the party's own screen shows. It is read from party_member, never derived from a
// request and never padded: party_member's primary key is player_id, which is the schema's
// "one party per player" (SES-D1), so a player cannot be in two parties and cannot appear
// twice in one.
type Roster struct {
	PartyID  string
	LeaderID string
	Players  []string
	Revision int
}

// RosterByID reads a party for a matchmaker filling a match's roster. The party row and
// its members come from one statement, so the revision and the members are from the same
// moment rather than two; ErrPartyNotFound is a party that does not exist.
func (d *DB) RosterByID(ctx context.Context, partyID string) (*Roster, error) {
	rows, err := d.Pool.Query(ctx, `
		SELECT p.party_id::text, p.leader_id::text, p.revision, m.player_id::text
		  FROM party p
		  LEFT JOIN party_member m ON m.party_id = p.party_id
		 WHERE p.party_id = $1
		 ORDER BY m.joined_at, m.player_id`, partyID)
	if err != nil {
		return nil, fmt.Errorf("store: read party roster: %w", err)
	}
	defer rows.Close()

	r := &Roster{}
	found := false
	for rows.Next() {
		var player *string
		if err := rows.Scan(&r.PartyID, &r.LeaderID, &r.Revision, &player); err != nil {
			return nil, fmt.Errorf("store: read party roster: %w", err)
		}
		found = true
		if player != nil {
			r.Players = append(r.Players, *player)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read party roster: %w", err)
	}
	if !found {
		return nil, ErrPartyNotFound
	}
	return r, nil
}

// withoutCredential returns the placement object with any credential removed: Session
// stores where a party was placed, never how to get in (04 rule 28). A placement that is
// not a JSON object is ErrInvalidTransition.
func withoutCredential(raw json.RawMessage) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%w: placement must be a JSON object", ErrInvalidTransition)
	}
	delete(obj, "credential")
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// TransitionParty applies t to the party, in one transaction with the party row locked,
// conditional on the party being in t.From: of two concurrent transitions of one party
// exactly one wins and the other is a StateConflictError (G6). A move to matched stores
// the match; a move to forming clears it and the ready flags. The revision moves, and the
// returned notices (party.updated to every member) are for the caller to publish after
// the commit, so a rolled-back transition emits nothing (03 R24).
func (d *DB) TransitionParty(ctx context.Context, partyID string, t Transition) (*Party, []Notice, error) {
	if !transitions[[2]string{t.From, t.To}] {
		return nil, nil, fmt.Errorf("%w: %s to %s", ErrInvalidTransition, t.From, t.To)
	}
	var placement json.RawMessage
	switch {
	case t.To == StateMatched && (t.MatchID == "" || len(t.Placement) == 0):
		return nil, nil, fmt.Errorf("%w: matched needs match_id and placement", ErrInvalidTransition)
	case t.To != StateMatched && (t.MatchID != "" || len(t.Placement) != 0):
		return nil, nil, fmt.Errorf("%w: only matched carries a match", ErrInvalidTransition)
	case t.To == StateMatched:
		var err error
		if placement, err = withoutCredential(t.Placement); err != nil {
			return nil, nil, err
		}
	}

	var (
		p       *Party
		notices []Notice
	)
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var err error
		p, err = loadParty(ctx, tx, partyID, true)
		if errors.Is(err, ErrNotInParty) {
			return ErrPartyNotFound
		}
		if err != nil {
			return err
		}
		if p.State != t.From {
			return &StateConflictError{Current: p.State}
		}
		if t.Revision != nil && *t.Revision != p.Revision {
			return &RevisionMismatchError{Current: p.Revision}
		}
		var matchID any
		if t.MatchID != "" {
			matchID = t.MatchID
		}
		if _, err := tx.Exec(ctx, `
			UPDATE party SET state = $2, state_changed_at = now(), match_id = $3, match_placement = $4
			WHERE party_id = $1`, p.ID, t.To, matchID, nullableJSON(placement)); err != nil {
			return fmt.Errorf("store: transition party: %w", err)
		}
		if t.To == StateForming {
			// Back in the lobby: nobody is ready for the next launch or queue yet, as
			// after a direct launch's return.
			if _, err := tx.Exec(ctx, `UPDATE party_member SET ready = false WHERE party_id = $1`, p.ID); err != nil {
				return fmt.Errorf("store: clear ready: %w", err)
			}
		}
		if err := bumpRevision(ctx, tx, p); err != nil {
			return err
		}
		if err := reload(ctx, tx, p); err != nil {
			return err
		}
		notices = updated(p)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return p, notices, nil
}

func nullableJSON(raw json.RawMessage) any {
	if raw == nil {
		return nil
	}
	return []byte(raw)
}
