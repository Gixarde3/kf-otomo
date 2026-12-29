package allocation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// RosterMember is one player of a peer-hosted match's roster as the Allocator signs it
// (docs/p2p-wire-contract.md §3.4). The items go as owned_items; an Allocator from before the
// rename reads only the deprecated owned_spells, so update the Allocator before this service.
type RosterMember struct {
	PlayerID    string   `json:"player_id"`
	DisplayName string   `json:"display_name"`
	Loadout     []string `json:"loadout"`
	OwnedItems  []string `json:"owned_items"`
}

// maxRosterEnvelope bounds the Allocator's answer: 64 members with their item lists, which the
// signed roster carries twice while owned_spells is a deprecated alias of owned_items, and the
// payload twice (as JSON and as base64). The Allocator's roster_owned_test holds its largest
// answer to this.
const maxRosterEnvelope = 2 << 20

// SignRoster asks the Allocator to sign the roster of a live p2p_host match and returns its
// envelope ({roster, payload, kid, signature}) exactly as answered, for the player route to pass
// on. ErrMatchOver when the Allocator holds no live allocation for the match; a *RefusedError
// for its other refusals (not_p2p, no_host, host_not_in_roster, invalid_request); ErrUnavailable
// when it cannot be asked. Not retried: the player who asked retries.
func (c *Client) SignRoster(ctx context.Context, matchID string, members []RosterMember) (json.RawMessage, error) {
	payload, err := json.Marshal(struct {
		Members []RosterMember `json:"members"`
	}{members})
	if err != nil {
		return nil, fmt.Errorf("encode the roster: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+reservePath+"/"+url.PathEscape(matchID)+"/roster", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("%w: build the request: %w", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRosterEnvelope))
	if err != nil {
		return nil, fmt.Errorf("%w: read the answer: %w", ErrUnavailable, err)
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		if !json.Valid(body) {
			return nil, &RefusedError{Status: resp.StatusCode, Code: "bad_response"}
		}
		return json.RawMessage(body), nil
	case resp.StatusCode >= 500:
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	var e errorEnvelope
	_ = json.Unmarshal(body, &e)
	if resp.StatusCode == http.StatusNotFound || e.Error.Code == "allocation_ended" {
		return nil, ErrMatchOver
	}
	return nil, &RefusedError{Status: resp.StatusCode, Code: e.Error.Code}
}
