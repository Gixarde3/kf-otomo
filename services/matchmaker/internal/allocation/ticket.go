package allocation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// ErrMatchOver is returned by Ticket when the Allocator holds no live allocation for the match:
// it ended, or the Allocator never held it. Either way there is nothing to join, which is a
// different answer from an Allocator that could not be asked.
var ErrMatchOver = errors.New("the match has no live allocation")

// Ticket is one player's join ticket for a match: the signed claim, when it expires, and the
// allocation it was signed for.
type Ticket struct {
	AllocationID string    `json:"allocation_id"`
	Value        string    `json:"ticket"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// Ticket asks the Allocator for one player's join ticket for a live match
// (POST /internal/matches/{match_id}/tickets). Tickets are minted per request and never stored
// (03-matchmaker R21), so a reconnecting player gets a fresh one each time. A server error or a
// lost connection is retried once, as a reservation is.
func (c *Client) Ticket(ctx context.Context, matchID, playerID string) (Ticket, error) {
	return c.TicketWithKey(ctx, matchID, playerID, "")
}

// TicketWithKey is Ticket for a player who may be a p2p_host room's host (design 31 §2): a
// non-empty hostKey (base64url Ed25519 public key) asks for a host claim bound to it. The
// Allocator's refusals (not_host, host_key_required, not_p2p, invalid_request) come back as a
// *RefusedError carrying the code.
func (c *Client) TicketWithKey(ctx context.Context, matchID, playerID, hostKey string) (Ticket, error) {
	if matchID == "" || playerID == "" {
		return Ticket{}, errors.New("mint a ticket: match id and player id are required")
	}
	body := map[string]string{"player_id": playerID}
	if hostKey != "" {
		body["host_key"] = hostKey
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Ticket{}, fmt.Errorf("mint a ticket: %w", err)
	}
	var lastErr error
	for attempt := range 2 {
		if attempt > 0 {
			if err := pause(ctx); err != nil {
				return Ticket{}, err
			}
		}
		got, err := c.postTicket(ctx, matchID, payload)
		if err == nil {
			return got, nil
		}
		lastErr = err
		if !retryable(err) {
			return Ticket{}, err
		}
	}
	return Ticket{}, lastErr
}

// postTicket is one ticket attempt.
func (c *Client) postTicket(ctx context.Context, matchID string, payload []byte) (Ticket, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+reservePath+"/"+url.PathEscape(matchID)+"/tickets", bytes.NewReader(payload))
	if err != nil {
		return Ticket{}, &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)

	resp, err := c.http.Do(req)
	if err != nil {
		return Ticket{}, &UnavailableError{Err: err}
	}
	defer drainClose(resp)

	switch {
	case resp.StatusCode == http.StatusOK:
		var got Ticket
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&got); err != nil {
			return Ticket{}, &UnavailableError{Err: fmt.Errorf("decode the ticket: %w", err)}
		}
		if got.Value == "" || got.AllocationID == "" {
			return Ticket{}, &UnavailableError{Err: errors.New("the allocator answered a ticket with no claim")}
		}
		return got, nil
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusConflict:
		// A 409 is the match being over unless the code says it is about the host key.
		code, detail := errorDetail(resp)
		if code == "host_key_required" || code == "not_p2p" {
			return Ticket{}, &RefusedError{Status: resp.StatusCode, Code: code, Detail: detail}
		}
		return Ticket{}, fmt.Errorf("match %s: %w", matchID, ErrMatchOver)
	case resp.StatusCode >= 500:
		return Ticket{}, &UnavailableError{Status: resp.StatusCode}
	default:
		code, detail := errorDetail(resp)
		return Ticket{}, &RefusedError{Status: resp.StatusCode, Code: code, Detail: detail}
	}
}
