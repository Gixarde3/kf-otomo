package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// eventsPath is Session's match event route (03-matchmaker §7.3, MS-2). It admits the
// matchmaker role only, and accepts match.found, match.failed and match.returned.
const eventsPath = "/internal/session/events"

// TypeMatchFound is the event a member of a party whose match was written is sent (§4 step 7,
// design/19 step 4): `{match_id, party_id, revision}`. It carries no join credential and no
// placement: a client reads GET /api/player/match for where to connect and asks
// POST /api/player/match/ticket for a ticket, which is minted per request and never stored
// (R21), so nothing secret sits in the event stream.
const TypeMatchFound = "match.found"

// TypeMatchFailed is the event a member of a party whose queue ended without a match is sent
// (§7.2): `{party_id, revision, reason}`.
const TypeMatchFailed = "match.failed"

// TypeMatchReturned is the event a member of a party whose match ended is sent (§7.2):
// `{match_id, party_id, revision, reason}`, the reason being the Allocator's.
const TypeMatchReturned = "match.returned"

// Emit sends one match event to one player through Session's event producer, so it reaches a
// long-poll held on any Session instance (MS-2). It is not retried: an event is a notice
// about a fact already committed here, and a player who misses it still reads the queue's
// state from GET /api/player/match.
func (c *Client) Emit(ctx context.Context, playerID, eventType string, payload any) error {
	if playerID == "" {
		return errors.New("emit an event: player id is required")
	}
	body, err := json.Marshal(map[string]any{"player_id": playerID, "type": eventType, "payload": payload})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+eventsPath, bytes.NewReader(body))
	if err != nil {
		return &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)

	resp, err := c.http.Do(req)
	if err != nil {
		return &UnavailableError{Err: err}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode >= 500:
		return &UnavailableError{Status: resp.StatusCode}
	default:
		return &RefusedError{Status: resp.StatusCode, Detail: detail(resp)}
	}
}

// MatchFailed ends a party's queue without a match (R15): the party moves queued → forming in
// Session, then every member gets one match.failed with the party's revision as Session last
// answered it, so the event names the revision after the move. Members are read from Session's
// roster, never from the queue entry, which names no player. Every member is tried; the errors
// are joined.
func (c *Client) MatchFailed(ctx context.Context, partyID, reason string) error {
	moved := c.returnToForming(ctx, partyID, StateQueued)
	return errors.Join(moved,
		c.tellParty(ctx, partyID, TypeMatchFailed, map[string]any{"party_id": partyID, "reason": reason}))
}

// MatchReturned ends a party's match (§4 step 9): the party moves matched → forming in Session,
// so it can queue again, then every member gets one match.returned, the same way MatchFailed
// tells them.
func (c *Client) MatchReturned(ctx context.Context, matchID, partyID, reason string) error {
	moved := c.returnToForming(ctx, partyID, StateMatched)
	return errors.Join(moved, c.tellParty(ctx, partyID, TypeMatchReturned,
		map[string]any{"match_id": matchID, "party_id": partyID, "reason": reason}))
}

// PartyMatched moves a party queued → matched in Session once its match is written (§4 step 7),
// with the match id and the placement a member's GET /party shows. The placement is the
// Allocator's descriptor, which carries no credential. A party that is no longer queued is left
// where it is: the queue entry is the truth (R23), and Session's state follows it.
func (c *Client) PartyMatched(ctx context.Context, matchID, partyID string, placement json.RawMessage) error {
	err := c.Transition(ctx, partyID, Transition{From: StateQueued, To: StateMatched, MatchID: matchID, Placement: placement})
	if errors.Is(err, ErrStateConflict) {
		return nil
	}
	return err
}

// MatchFound tells every member of a party that was just moved into a match (§4 step 7): one
// match.found each, with the revision Session answers for the roster, which is the one after the
// move to matched when PartyMatched ran first.
func (c *Client) MatchFound(ctx context.Context, matchID, partyID string) error {
	return c.tellParty(ctx, partyID, TypeMatchFound, map[string]any{"match_id": matchID, "party_id": partyID})
}

// returnToForming moves a party from `from` back to forming. A party already elsewhere is not an
// error: the move is conditional, and a party that left `from` some other way needs nothing.
func (c *Client) returnToForming(ctx context.Context, partyID, from string) error {
	err := c.Transition(ctx, partyID, Transition{From: from, To: StateForming})
	if err == nil || errors.Is(err, ErrStateConflict) {
		return nil
	}
	return fmt.Errorf("move party %s back to forming: %w", partyID, err)
}

// tellParty sends payload, with the roster's revision added, to every member of a party.
func (c *Client) tellParty(ctx context.Context, partyID, eventType string, payload map[string]any) error {
	roster, err := c.Roster(ctx, partyID)
	if err != nil {
		return fmt.Errorf("read the members to tell: %w", err)
	}
	payload["revision"] = roster.Revision
	var errs []error
	for _, playerID := range roster.Players {
		if err := c.Emit(ctx, playerID, eventType, payload); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
