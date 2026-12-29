package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// The party states this service moves a party through on Session's state route (03-matchmaker
// §6.2, §7.3): forming while it is not queued, queued while its entry waits, matched while its
// match is live.
const (
	StateForming = "forming"
	StateQueued  = "queued"
	StateMatched = "matched"
)

// Transition is one move on the state route, conditional on From. Revision, when set, must be
// the party's current revision (R5). MatchID and Placement belong only to a move to matched.
type Transition struct {
	From      string          `json:"from"`
	To        string          `json:"to"`
	Revision  *int            `json:"revision,omitempty"`
	MatchID   string          `json:"match_id,omitempty"`
	Placement json.RawMessage `json:"placement,omitempty"`
}

var (
	// ErrStateConflict is matched by a *StateConflictError: the party was no longer in From.
	ErrStateConflict = errors.New("session: the party is in another state")
	// ErrRevisionMismatch is matched by a *RevisionMismatchError: the party changed since the
	// revision the move named.
	ErrRevisionMismatch = errors.New("session: the party's revision has moved on")
)

// StateConflictError is Session's 409 state_conflict, with the state the party is in now.
type StateConflictError struct{ Current string }

func (e *StateConflictError) Error() string {
	return "session: the party is " + e.Current + ", not in the state the move expected"
}

// Is makes errors.Is(err, ErrStateConflict) true.
func (e *StateConflictError) Is(target error) bool { return target == ErrStateConflict }

// RevisionMismatchError is Session's 409 revision_mismatch, with the party's revision now.
type RevisionMismatchError struct{ Current int }

func (e *RevisionMismatchError) Error() string {
	return fmt.Sprintf("session: the party is at revision %d", e.Current)
}

// Is makes errors.Is(err, ErrRevisionMismatch) true.
func (e *RevisionMismatchError) Is(target error) bool { return target == ErrRevisionMismatch }

// Transition moves a party on Session's state route (POST /internal/session/parties/{id}/state).
// It is not retried: the move is conditional on From, so a caller that retries after a lost
// answer gets a state conflict naming the state it already reached, and decides from that.
func (c *Client) Transition(ctx context.Context, partyID string, t Transition) error {
	if partyID == "" {
		return errors.New("move a party: party id is required")
	}
	body, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("move party %s: %w", partyID, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+rosterPrefix+url.PathEscape(partyID)+"/state", bytes.NewReader(body))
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
	case resp.StatusCode == http.StatusNoContent:
		return nil
	case resp.StatusCode == http.StatusNotFound:
		return &PartyNotFoundError{PartyID: partyID}
	case resp.StatusCode == http.StatusConflict:
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Details struct {
					Current         string `json:"current"`
					CurrentRevision int    `json:"current_revision"`
				} `json:"details"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&env)
		switch env.Error.Code {
		case "state_conflict":
			return &StateConflictError{Current: env.Error.Details.Current}
		case "revision_mismatch":
			return &RevisionMismatchError{Current: env.Error.Details.CurrentRevision}
		}
		return &RefusedError{Status: resp.StatusCode, Detail: env.Error.Code}
	case resp.StatusCode >= 500:
		return &UnavailableError{Status: resp.StatusCode}
	default:
		return &RefusedError{Status: resp.StatusCode, Detail: detail(resp)}
	}
}
