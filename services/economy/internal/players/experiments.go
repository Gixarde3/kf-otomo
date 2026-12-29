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

// ErrExperimentsUnavailable is wrapped by every failure to learn a player's experiment
// assignments. The caller resolves the values as written (the control's) on it.
var ErrExperimentsUnavailable = errors.New("session could not report the experiment assignments")

// Experiments asks Session for one player's experiment assignments
// (GET /internal/session/players/{player_id}/experiments, design/37 §10.3), presenting
// session_economy.key, and answers experiment id to variant. The economy computes an
// unconditional experiment's variant itself; it asks only about a conditional one, which Session
// serves to the players it enrolled.
func (c *Client) Experiments(ctx context.Context, id uuid.UUID) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/internal/session/players/"+url.PathEscape(id.String())+"/experiments", nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExperimentsUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExperimentsUnavailable, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: session answered %d", ErrExperimentsUnavailable, resp.StatusCode)
	}
	var b struct {
		Experiments []struct {
			Experiment string `json:"experiment"`
			Variant    string `json:"variant"`
		} `json:"experiments"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, fmt.Errorf("%w: the answer is not JSON: %v", ErrExperimentsUnavailable, err)
	}
	out := make(map[string]string, len(b.Experiments))
	for _, a := range b.Experiments {
		out[a.Experiment] = a.Variant
	}
	return out, nil
}

// ExperimentReader is anything that answers a player's assignments; *Client is the shipping one.
type ExperimentReader interface {
	Experiments(ctx context.Context, id uuid.UUID) (map[string]string, error)
}

// ExperimentCache keeps Session's answers for ttl, so a shelf read and the purchase after it ask
// once. Failures are not cached.
type ExperimentCache struct {
	src ExperimentReader
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[uuid.UUID]experimentEntry
}

type experimentEntry struct {
	variants map[string]string
	until    time.Time
}

// NewExperimentCache wraps src. A ttl of zero or less means 30 s.
func NewExperimentCache(src ExperimentReader, ttl time.Duration) *ExperimentCache {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &ExperimentCache{src: src, ttl: ttl, now: time.Now, entries: map[uuid.UUID]experimentEntry{}}
}

// Experiments answers from the cache when it holds a fresh answer, and from src otherwise.
func (c *ExperimentCache) Experiments(ctx context.Context, id uuid.UUID) (map[string]string, error) {
	now := c.now()
	c.mu.Lock()
	if e, ok := c.entries[id]; ok && now.Before(e.until) {
		c.mu.Unlock()
		return e.variants, nil
	}
	c.mu.Unlock()
	v, err := c.src.Experiments(ctx, id)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if len(c.entries) >= maxAgeEntries {
		c.entries = map[uuid.UUID]experimentEntry{}
	}
	c.entries[id] = experimentEntry{variants: v, until: now.Add(c.ttl)}
	c.mu.Unlock()
	return v, nil
}
