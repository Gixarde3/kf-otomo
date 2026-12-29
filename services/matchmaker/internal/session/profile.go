package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// profilePrefix is Session's internal profile read, GET /internal/session/players/{player_id}.
const profilePrefix = "/internal/session/players/"

// DisplayName reads one player's display name from Session's internal profile read (behind the
// same session_matchmaker.key as the roster read). It is what a peer-hosted match's roster shows
// for the player. A player Session does not hold is an error: a roster names real players.
func (c *Client) DisplayName(ctx context.Context, playerID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+profilePrefix+url.PathEscape(playerID), nil)
	if err != nil {
		return "", &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", &UnavailableError{Err: err}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	switch {
	case resp.StatusCode == http.StatusOK:
		var p struct {
			DisplayName string `json:"display_name"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&p); err != nil {
			return "", &RefusedError{Status: resp.StatusCode, Detail: "the body is not a profile: " + err.Error()}
		}
		return p.DisplayName, nil
	case resp.StatusCode >= 500:
		return "", &UnavailableError{Status: resp.StatusCode}
	default:
		return "", &RefusedError{Status: resp.StatusCode, Detail: detail(resp)}
	}
}
