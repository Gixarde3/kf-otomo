// Package economy is chat's client for the one question an attachment asks: does this player own
// this item?
//
// An attachment is an item id. "Owned" is inventory, which Economy owns, so chat never keeps a
// copy of it — an attachment granted or consumed a second ago must be usable or unusable now,
// and a cached answer would be a lie with a window on it.
//
// The read is Economy's internal ownership route, admitted to chat's key alone: a boolean about
// one possession, for a caller that is not the player and holds no player token.
package economy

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

// The ownership read, on the configured Economy URL.
//
//	GET /internal/economy/players/{player_id}/items/{item_id}
//	200 {"player_id": "...", "item_id": "...", "owned": true}
//
// The answer is a body rather than a status, so "the route is not there" cannot be mistaken
// for "the player does not own it": a player who holds nothing is a 200 with owned=false, and
// the route never answers 404 for an unknown player. A 404 is therefore a route that is not
// deployed — chat is talking to an Economy that predates the read, or to something that is not
// Economy at all — and it fails closed as an unavailability rather than as a refusal of the
// attachment. See Owns.
const ownershipPrefix = "/internal/economy/players/"

// maxBody bounds one answer; it is three short strings.
const maxBody = 4 << 10

// The classes of failure, for the same reason the session client has them: an unavailable
// Economy is worth another attempt, a refusal needs a deployment, and a route that does not
// exist needs the platform.
var (
	// ErrRefused is matched by a *RefusedError: 401/403 or a body that is not the contract.
	ErrRefused = errors.New("economy refused the ownership read")

	// ErrUnavailable is matched by an *UnavailableError: a transport error, a timeout or a
	// 5xx.
	ErrUnavailable = errors.New("economy is unavailable")

	// ErrNoRoute is matched by the error a 404 produces: Economy answered at a path it does not
	// serve. It is separate from ErrUnavailable because the fix is a deployment, not a retry —
	// and separate from "not owned", which is a 200.
	ErrNoRoute = errors.New("economy serves no ownership read")
)

// RefusedError is Economy's answer that it will not serve this read as it stands.
type RefusedError struct {
	Status int
	Detail string
}

func (e *RefusedError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("economy refused the ownership read (%d)", e.Status)
	}
	return fmt.Sprintf("economy refused the ownership read (%d): %s", e.Status, e.Detail)
}

func (e *RefusedError) Is(target error) bool { return target == ErrRefused }

// UnavailableError is a failure that says nothing about the ownership itself.
type UnavailableError struct {
	Status int
	Err    error
}

func (e *UnavailableError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("economy is unavailable (%d)", e.Status)
	}
	return "economy is unavailable: " + e.Err.Error()
}

func (e *UnavailableError) Unwrap() error { return e.Err }

func (e *UnavailableError) Is(target error) bool { return target == ErrUnavailable }

// defaultTimeout bounds one attempt. A send waits on it, so it is short.
const defaultTimeout = 2 * time.Second

// Client reads attachment ownership from Economy's internal listener.
type Client struct {
	baseURL string
	key     string
	http    *http.Client
}

// New returns a client reading from baseURL with the service key key. A timeout of zero or
// less means defaultTimeout. Redirects are not followed, for the same reason the session
// client does not follow them.
func New(baseURL, key string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		key:     strings.TrimSpace(key),
		http: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Owns reports whether playerID owns itemID.
//
// Economy answers `owned: false` (200) for a player who holds nothing, and never 404s an unknown
// player or an unknown item, so a 404 here means the route itself is not deployed. Chat treats
// that as an unavailability — the send is refused with ownership_unavailable (503), retryable —
// and deliberately not as `attachment_not_owned` (422), which would tell a player they do not own
// something they might. It is never a 500: a missing route on a dependency is a deployment state,
// not a defect in the request.
func (c *Client) Owns(ctx context.Context, playerID, itemID string) (bool, error) {
	if playerID == "" {
		return false, errors.New("read ownership: player id is required")
	}
	if itemID == "" {
		return false, errors.New("read ownership: item id is required")
	}
	path := ownershipPrefix + url.PathEscape(playerID) + "/items/" + url.PathEscape(itemID)
	body, status, err := c.get(ctx, path)
	if err != nil {
		return false, err
	}
	switch {
	case status == http.StatusOK:
		var answer struct {
			Owned bool `json:"owned"`
		}
		if err := json.Unmarshal(body, &answer); err != nil {
			return false, &RefusedError{Status: status, Detail: "the body is not an ownership answer: " + err.Error()}
		}
		return answer.Owned, nil
	case status == http.StatusNotFound:
		// Not "does not own": Economy answers owned=false for a player holding nothing, so a
		// 404 is the route missing from the Economy chat is pointed at. Failing closed as an
		// unavailability is the only answer that neither admits an unchecked attachment nor
		// accuses the player.
		return false, fmt.Errorf("%w: no ownership route at %s", ErrNoRoute, path)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return false, &RefusedError{Status: status, Detail: detail(body)}
	case status >= 500:
		return false, &UnavailableError{Status: status}
	default:
		return false, &RefusedError{Status: status, Detail: detail(body)}
	}
}

// get performs one request and returns the body and status.
func (c *Client) get(ctx context.Context, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, 0, &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, &UnavailableError{Err: err}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, 0, &UnavailableError{Status: resp.StatusCode, Err: err}
	}
	return body, resp.StatusCode, nil
}

// detail is the front of Economy's error body, for a log line.
func detail(body []byte) string {
	const limit = 512
	if len(body) > limit {
		body = body[:limit]
	}
	return strings.TrimSpace(string(body))
}
