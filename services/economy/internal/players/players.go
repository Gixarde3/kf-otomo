// Package players answers one question for the economy: does this player exist in the platform's
// identity.
//
// The economy does not own accounts. A reward row is recorded against a player id, and without
// this check the id is whatever the caller sent, so a game server could record rows for ids no
// account will ever log in as. The question goes to Session, the service that holds the player's
// profile row, on a read it already serves (GET /internal/session/players/{player_id}). Only the
// status is used: the body, which carries the profile, is never read.
//
// Fail-closed is the rule. Anything but a 200 or Session's own 404 player_not_found means the
// question was not answered, and an unanswered question is never a yes.
package players

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
)

// Client asks Session whether a player exists. It implements entitlement.PlayerChecker.
type Client struct {
	base string
	key  string
	http *http.Client
}

// New builds a client for Session's internal listener at base, presenting the key in keyPath
// (session_economy.key). timeout bounds one question.
func New(base, keyPath string, timeout time.Duration) (*Client, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read the session key %q: %w", keyPath, err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return nil, fmt.Errorf("the session key %q is empty", keyPath)
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &Client{
		base: strings.TrimRight(base, "/"),
		key:  key,
		http: &http.Client{
			Timeout: timeout,
			// A redirect would carry the bearer key to wherever it points.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// CheckPlayer returns nil when the player exists, entitlement.ErrPlayerNotFound when Session says
// there is no such player, and an error wrapping entitlement.ErrPlayersUnavailable otherwise.
func (c *Client) CheckPlayer(ctx context.Context, id uuid.UUID) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/internal/session/players/"+url.PathEscape(id.String()), nil)
	if err != nil {
		return fmt.Errorf("%w: %v", entitlement.ErrPlayersUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", entitlement.ErrPlayersUnavailable, err)
	}
	defer resp.Body.Close()
	// Bounded, and only read for the 404: a 200's body is a profile this service has no business
	// looking at.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusNotFound:
		// Session answers 404 player_not_found for an unknown player. A 404 from anything else (a
		// wrong URL, a proxy in the way) must not read as "no such player", or every mint would be
		// refused as that and the real fault would hide behind it.
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &envelope) == nil && envelope.Error.Code == "player_not_found" {
			return fmt.Errorf("%w: %s", entitlement.ErrPlayerNotFound, id)
		}
	}
	return fmt.Errorf("%w: session answered %d", entitlement.ErrPlayersUnavailable, resp.StatusCode)
}

// CreatedAt answers when the player's profile was made, from the same read CheckPlayer asks
// (Session's GET /internal/session/players/{player_id}, its created_at). The answer never changes
// for a player, so a caller may keep it. entitlement.ErrPlayerNotFound for an unknown player; an
// error wrapping entitlement.ErrPlayersUnavailable when Session could not be asked or did not say
// (a Session older than the field answers no created_at).
func (c *Client) CreatedAt(ctx context.Context, id uuid.UUID) (time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/internal/session/players/"+url.PathEscape(id.String()), nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %v", entitlement.ErrPlayersUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %v", entitlement.ErrPlayersUnavailable, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK:
		var profile struct {
			CreatedAt *time.Time `json:"created_at"`
		}
		if err := json.Unmarshal(body, &profile); err != nil || profile.CreatedAt == nil || profile.CreatedAt.IsZero() {
			return time.Time{}, fmt.Errorf("%w: session answered no created_at", entitlement.ErrPlayersUnavailable)
		}
		return profile.CreatedAt.UTC(), nil
	case http.StatusNotFound:
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &envelope) == nil && envelope.Error.Code == "player_not_found" {
			return time.Time{}, fmt.Errorf("%w: %s", entitlement.ErrPlayerNotFound, id)
		}
	}
	return time.Time{}, fmt.Errorf("%w: session answered %d", entitlement.ErrPlayersUnavailable, resp.StatusCode)
}
