package economy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// ownedPath is Economy's batch ownership read, admitted to the matchmaker's key only.
const ownedPath = "/internal/economy/players/owned"

// OwnedItems reads, for each player, the items they hold whose id starts with prefix: what a
// peer-hosted match's roster lists as each player's owned_items. Every named player is in the
// answer. Not retried; the player who asked for the roster retries.
func (c *Client) OwnedItems(ctx context.Context, playerIDs []string, prefix string) (map[string][]string, error) {
	payload, err := json.Marshal(map[string]any{"player_ids": playerIDs, "prefix": prefix})
	if err != nil {
		return nil, fmt.Errorf("encode the request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+ownedPath, bytes.NewReader(payload))
	if err != nil {
		return nil, &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &UnavailableError{Err: err}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	switch {
	case resp.StatusCode == http.StatusOK:
		var got struct {
			Players map[string][]string `json:"players"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&got); err != nil {
			return nil, &RefusedError{Status: resp.StatusCode, Detail: "the body is not an owned-items answer: " + err.Error()}
		}
		for _, id := range playerIDs {
			if _, ok := got.Players[id]; !ok {
				return nil, &RefusedError{Status: resp.StatusCode, Detail: "the answer omits player " + id}
			}
		}
		return got.Players, nil
	case resp.StatusCode >= 500:
		return nil, &UnavailableError{Status: resp.StatusCode}
	default:
		return nil, &RefusedError{Status: resp.StatusCode, Detail: detail(resp)}
	}
}
