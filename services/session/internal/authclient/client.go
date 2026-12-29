// Package authclient is Session's client for the one read it makes of Auth's internal API: a
// player's linked accounts, for the staff player page (design/21 §9).
//
// Session does not read Auth's tables (one database per service, design/00), and the player
// detail route is Session's, so it asks. Every call presents auth_session.key (D4) to Auth's
// internal listener, which is on otomo-net only.
//
// A staff page must not wait on another service: the call has a short deadline of its own, and
// any failure is reported as an error the page shows as "unavailable" rather than as a failed
// page.
package authclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultTimeout is SESSION_AUTH_TIMEOUT's default: one indexed read behind one service.
const DefaultTimeout = time.Second

// ErrNotConfigured: no URL or key, so there is nothing to call.
var ErrNotConfigured = errors.New("authclient: no URL or key configured")

// ErrUnexpectedAnswer: a status or body this client does not understand.
var ErrUnexpectedAnswer = errors.New("authclient: unexpected answer")

// LinkedAccount is one way a player signs in, as Auth reports it: never a credential or a
// stored hash, only the method, its times and a hint safe to show staff.
type LinkedAccount struct {
	Method      string  `json:"method"`
	LinkedAt    string  `json:"linked_at"`
	LastLoginAt *string `json:"last_login_at"`
	DisplayHint *string `json:"display_hint"`
}

// Client calls Auth. Build it with New.
type Client struct {
	base    string
	key     string
	timeout time.Duration
	http    *http.Client
}

// New returns a client for Auth's internal API at baseURL, presenting key, with timeout per
// call (DefaultTimeout when it is not positive).
func New(baseURL, key string, timeout time.Duration, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), key: key, timeout: timeout, http: httpClient}
}

// LinkedAccounts reads playerID's linked accounts. A player Auth has no account for is an
// empty list, which is a real answer ("none"), not an error.
func (c *Client) LinkedAccounts(ctx context.Context, playerID string) ([]LinkedAccount, error) {
	if c == nil || c.base == "" || c.key == "" {
		return nil, ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	path := "/internal/auth/accounts/" + url.PathEscape(playerID) + "/identities"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("authclient: GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("authclient: read GET %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: GET %s: status %d", ErrUnexpectedAnswer, path, resp.StatusCode)
	}
	var out struct {
		Identities []LinkedAccount `json:"identities"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%w: GET %s: %v", ErrUnexpectedAnswer, path, err)
	}
	if out.Identities == nil {
		out.Identities = []LinkedAccount{}
	}
	return out.Identities, nil
}
