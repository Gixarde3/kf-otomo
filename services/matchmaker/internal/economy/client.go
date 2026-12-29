// Package economy is the matchmaker's client for Economy's match-claim route.
//
// It exists because of decision T1: a reward is paid only against a match the platform observed,
// and the platform's observation is this service's own record that it registered the match and
// that it ended. The matchmaker is therefore the only caller holding economy_matchmaker.key, and
// this package is the only place that key is used.
package economy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// The path this client posts to, on the matchmaker's configured Economy URL. It is Economy's
// internal listener, which admits only the matchmaker role on this route.
const claimPath = "/internal/economy/matches"

// The two classes of failure, and why they are types rather than strings.
var (
	// ErrRefused is matched by a *RefusedError: Economy answered in a way that says the claim
	// itself, the key or the role is wrong. Presenting it again changes nothing, so this client
	// does not retry it and the claim sweep backs off hard.
	ErrRefused = errors.New("economy refused the claim")

	// ErrUnavailable is matched by an *UnavailableError: a transport error, a timeout or a 5xx.
	// Re-presenting the claim may well work, so the client retries once and the sweep retries
	// again later.
	ErrUnavailable = errors.New("economy is unavailable")
)

// RefusedError is Economy's answer that it will not record this claim as it stands: a 4xx, an
// unexpected status, or a redirect this client refuses to follow.
type RefusedError struct {
	Status int    // the HTTP status, 0 when Economy answered something unreadable
	Detail string // the code and message Economy sent, trimmed; never the key
}

func (e *RefusedError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("economy refused the claim (%d)", e.Status)
	}
	return fmt.Sprintf("economy refused the claim (%d): %s", e.Status, e.Detail)
}

// Is makes errors.Is(err, ErrRefused) true for every refusal.
func (e *RefusedError) Is(target error) bool { return target == ErrRefused }

// UnavailableError is a failure that says nothing about the claim: the connection, the timeout,
// or a 5xx. It is what the retry is for.
type UnavailableError struct {
	Status int   // the HTTP status, 0 for a transport failure
	Err    error // the transport, encoding or timeout error
}

func (e *UnavailableError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("economy is unavailable (%d)", e.Status)
	}
	return "economy is unavailable: " + e.Err.Error()
}

func (e *UnavailableError) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrUnavailable) true for every unavailability.
func (e *UnavailableError) Is(target error) bool { return target == ErrUnavailable }

// defaultTimeout bounds one attempt. A match end is not a request path: a slow Economy must not
// hold the sweep's row lock for longer than it takes to give up and try again later.
const defaultTimeout = 5 * time.Second

// retryDelay is how long the single retry waits. A caller of this package has already failed
// once; a second immediate attempt mostly repeats the same connection error.
const retryDelay = 100 * time.Millisecond

// Client posts match claims to Economy's internal listener.
type Client struct {
	baseURL string
	key     string
	http    *http.Client
}

// claimBody mirrors Economy's POST /internal/economy/matches body. It is defined here rather
// than imported: the two services are separate modules on purpose, and a shared struct would
// couple their release cycles for the sake of one JSON object.
type claimBody struct {
	MatchID   string   `json:"match_id"`
	PlayerIDs []string `json:"player_ids"`
	Source    string   `json:"source"`
	EndedAt   string   `json:"ended_at,omitempty"`
	// Origin and HostPlayerID: who hosted the match (economy.trust p2p_host). Omitted when unknown.
	Origin       string `json:"origin,omitempty"`
	HostPlayerID string `json:"host_player_id,omitempty"`
}

// New returns a client posting to baseURL with the service key key. The key is the file's text
// (a base64url string), sent as the bearer token; surrounding whitespace is trimmed, because a
// trailing newline is not a valid header value and would fail every call. A timeout of zero or
// less means defaultTimeout.
//
// Redirects are not followed. Economy never answers one, so a 3xx comes from something in
// between, and following it would send the claim and the key to a server that is not the one
// configured — whose 204 would then read as a recorded match.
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

// Observe records that the players were in the match that ended at endedAt.
//
// It answers nil only on Economy's 204. Every other outcome is an error, because a claim that was
// not recorded means no reward can be paid, and swallowing it would turn a platform failure into
// a silent "the player was unlucky".
//
// One POST carries the whole roster rather than one per player: Economy records a match as a
// single fact and writes one row per player from it, so a per-player call would let a retry leave
// a half-recorded match. Re-observing a match is safe — Economy's write is idempotent on
// (match_id, player_id) — so a transient failure may be retried, and this client retries it
// exactly once. A refusal (4xx) is not retried: a wrong key or role needs a deployment, and
// retrying it here would only delay the report.
func (c *Client) Observe(ctx context.Context, matchID string, players []string, endedAt time.Time, source string) error {
	return c.ObserveOrigin(ctx, matchID, players, endedAt, source, "", "")
}

// ObserveOrigin is Observe plus who hosted the match: origin "dedicated" or "p2p_host" (empty: not
// sent, Economy reads dedicated) and, for p2p_host, the host's player id.
func (c *Client) ObserveOrigin(ctx context.Context, matchID string, players []string, endedAt time.Time, source, origin, hostPlayerID string) error {
	if matchID == "" {
		return errors.New("record a claim: match id is required")
	}
	if len(players) == 0 {
		return errors.New("record a claim: at least one player is required")
	}
	if source == "" {
		return errors.New("record a claim: source is required")
	}
	for _, playerID := range players {
		if playerID == "" {
			return errors.New("record a claim: a player id is missing")
		}
	}

	body := claimBody{MatchID: matchID, PlayerIDs: players, Source: source, Origin: origin, HostPlayerID: hostPlayerID}
	if !endedAt.IsZero() {
		body.EndedAt = endedAt.UTC().Format(time.RFC3339)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("record a claim: encode: %w", err)
	}

	// One attempt, then one retry, and the retry only for a failure that says nothing about the
	// claim itself.
	var lastErr error
	for attempt := range 2 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
			case <-time.After(retryDelay):
			}
		}
		err := c.post(ctx, payload)
		if err == nil {
			return nil
		}
		lastErr = err
		if !errors.Is(err, ErrUnavailable) {
			return err
		}
	}
	return lastErr
}

// post is one attempt: build the request, send it, and classify the answer.
func (c *Client) post(ctx context.Context, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+claimPath, bytes.NewReader(payload))
	if err != nil {
		return &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)

	resp, err := c.http.Do(req)
	if err != nil {
		// A refusal of the connection, not of the claim: DNS, connection refused, a timeout.
		return &UnavailableError{Err: err}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	switch {
	case resp.StatusCode == http.StatusNoContent:
		return nil
	case resp.StatusCode >= 500:
		// 502 from a proxy in front of a restarting Economy, or Economy's own 500: the claim may
		// be fine and the moment is not.
		return &UnavailableError{Status: resp.StatusCode}
	default:
		// 4xx, and anything else that is not a 204 — a redirect this client refused to follow, a
		// 2xx that is not the contract. None of them means "recorded", and none is fixed by
		// repeating the request.
		return &RefusedError{Status: resp.StatusCode, Detail: detail(resp)}
	}
}

// detail reads the front of Economy's error body for a log line. The body carries a code and a
// message and never a key; the limit keeps a proxy's HTML error page out of the database.
func detail(resp *http.Response) string {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return strings.TrimSpace(string(raw))
}
