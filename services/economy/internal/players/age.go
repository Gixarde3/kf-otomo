package players

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"uuid"
)

// The age states Session reports (GET /internal/session/players/{player_id}/age). A player with no
// recorded state reads as AgeUnknown.
const (
	AgeUnknown       = "unknown"
	AgeMinor         = "minor"
	AgeVerifiedAdult = "verified_adult"
)

// ErrAgeUnavailable is wrapped by every failure to learn a player's age state: a transport error,
// a timeout, a non-200, or a body that is not the contract. The caller fails closed on it.
var ErrAgeUnavailable = errors.New("session could not report the age state")

// AgeState is the part of Session's answer the economy uses.
type AgeState struct {
	State      string
	Restricted bool
}

// ageBody is Session's answer, as much of it as is read.
type ageBody struct {
	SchemaVersion int    `json:"schema_version"`
	AgeState      string `json:"age_state"`
	Restricted    bool   `json:"restricted"`
}

// AgeState asks Session for one player's age state, presenting session_economy.key.
func (c *Client) AgeState(ctx context.Context, id uuid.UUID) (AgeState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/internal/session/players/"+url.PathEscape(id.String())+"/age", nil)
	if err != nil {
		return AgeState{}, fmt.Errorf("%w: %v", ErrAgeUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return AgeState{}, fmt.Errorf("%w: %v", ErrAgeUnavailable, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode != http.StatusOK {
		return AgeState{}, fmt.Errorf("%w: session answered %d", ErrAgeUnavailable, resp.StatusCode)
	}
	var b ageBody
	if err := json.Unmarshal(body, &b); err != nil {
		return AgeState{}, fmt.Errorf("%w: the answer is not JSON: %v", ErrAgeUnavailable, err)
	}
	switch b.AgeState {
	case AgeUnknown, AgeMinor, AgeVerifiedAdult:
	default:
		return AgeState{}, fmt.Errorf("%w: unknown age_state %q", ErrAgeUnavailable, b.AgeState)
	}
	return AgeState{State: b.AgeState, Restricted: b.Restricted}, nil
}

// AgeReader is anything that answers a player's age state; *Client is the shipping one.
type AgeReader interface {
	AgeState(ctx context.Context, id uuid.UUID) (AgeState, error)
}

// AgeCache keeps Session's answers for ttl, so a burst of purchases asks once. Failures are not
// cached: the next call asks again.
type AgeCache struct {
	src AgeReader
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[uuid.UUID]ageEntry
}

type ageEntry struct {
	state AgeState
	until time.Time
}

// maxAgeEntries bounds the cache; past it, the cache is cleared rather than grown.
const maxAgeEntries = 50000

// NewAgeCache wraps src. A ttl of zero or less means 30 s.
func NewAgeCache(src AgeReader, ttl time.Duration) *AgeCache {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &AgeCache{src: src, ttl: ttl, now: time.Now, entries: map[uuid.UUID]ageEntry{}}
}

// AgeState answers from the cache when it holds a fresh answer, and from src otherwise.
func (c *AgeCache) AgeState(ctx context.Context, id uuid.UUID) (AgeState, error) {
	now := c.now()
	c.mu.Lock()
	if e, ok := c.entries[id]; ok && now.Before(e.until) {
		c.mu.Unlock()
		return e.state, nil
	}
	c.mu.Unlock()
	st, err := c.src.AgeState(ctx, id)
	if err != nil {
		return AgeState{}, err
	}
	c.mu.Lock()
	if len(c.entries) >= maxAgeEntries {
		c.entries = map[uuid.UUID]ageEntry{}
	}
	c.entries[id] = ageEntry{state: st, until: now.Add(c.ttl)}
	c.mu.Unlock()
	return st, nil
}
