package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// ErrNotHeld is returned by Match when the Allocator answers 404: it never held an allocation
// for the match. That is an answer, not a failure: a formation whose reservation never landed
// has nothing to release. It is distinct from ErrUnavailable, which says nothing.
var ErrNotHeld = errors.New("the allocator never held an allocation for the match")

// Held is what the Allocator holds for a match: the allocation, its status (reserved, active,
// ended or expired) and, once it is over, why.
type Held struct {
	AllocationID string
	Status       string
	EndReason    string
}

// Live reports whether the allocation still holds its server.
func (h Held) Live() bool { return h.Status == "reserved" || h.Status == "active" }

// heldResponse mirrors the part of the Allocator's GET /internal/matches/{match_id} answer this
// service reads.
type heldResponse struct {
	AllocationID string  `json:"allocation_id"`
	Status       string  `json:"status"`
	EndReason    *string `json:"end_reason"`
}

// Match asks the Allocator what it holds for a match (GET /internal/matches/{match_id}): its live
// allocation while there is one, otherwise the newest it held. It is the repair pass's question
// (03-matchmaker §7.4, R20), asked instead of assuming. A server error or a lost connection is
// retried once, as a reservation is; a 404 is ErrNotHeld.
func (c *Client) Match(ctx context.Context, matchID string) (Held, error) {
	if matchID == "" {
		return Held{}, errors.New("read a match's allocation: match id is required")
	}
	var lastErr error
	for attempt := range 2 {
		if attempt > 0 {
			if err := pause(ctx); err != nil {
				return Held{}, err
			}
		}
		held, err := c.getMatch(ctx, matchID)
		if err == nil {
			return held, nil
		}
		lastErr = err
		if !retryable(err) {
			return Held{}, err
		}
	}
	return Held{}, lastErr
}

// getMatch is one read attempt.
func (c *Client) getMatch(ctx context.Context, matchID string) (Held, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+reservePath+"/"+url.PathEscape(matchID), nil)
	if err != nil {
		return Held{}, &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Authorization", "Bearer "+c.key)

	resp, err := c.http.Do(req)
	if err != nil {
		return Held{}, &UnavailableError{Err: err}
	}
	defer drainClose(resp)

	switch {
	case resp.StatusCode == http.StatusOK:
		var body heldResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&body); err != nil {
			return Held{}, &UnavailableError{Status: resp.StatusCode, Err: fmt.Errorf("read the answer: %w", err)}
		}
		if body.AllocationID == "" || body.Status == "" {
			return Held{}, &RefusedError{Status: resp.StatusCode, Detail: "the answer carries no allocation_id or no status"}
		}
		held := Held{AllocationID: body.AllocationID, Status: body.Status}
		if body.EndReason != nil {
			held.EndReason = *body.EndReason
		}
		return held, nil
	case resp.StatusCode == http.StatusNotFound:
		return Held{}, fmt.Errorf("match %s: %w", matchID, ErrNotHeld)
	case resp.StatusCode >= 500:
		return Held{}, &UnavailableError{Status: resp.StatusCode}
	default:
		code, detail := errorDetail(resp)
		return Held{}, &RefusedError{Status: resp.StatusCode, Code: code, Detail: detail}
	}
}
