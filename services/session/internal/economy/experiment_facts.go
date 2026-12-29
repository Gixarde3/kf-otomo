package economy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/otomo-live/otomo/services/session/internal/experiments"
)

// FactsPath is the economy's internal route for the experiment metrics job (design/37 §11.2):
// money paid and matches finished per player window.
const FactsPath = "/internal/economy/experiment-facts"

// factsTimeout bounds one batch: a few hundred indexed sums, which is more than an item read.
const factsTimeout = 30 * CallTimeout

// EconomyFacts asks the economy what each window holds, in order: the money the player paid
// into a sink and the matches the platform recorded them finishing.
func (c *Client) EconomyFacts(ctx context.Context, windows []experiments.FactWindow) ([]experiments.EconomyFact, error) {
	if c == nil || c.base == "" || c.key == "" {
		return nil, ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, factsTimeout)
	defer cancel()
	body, err := json.Marshal(map[string]any{"windows": windows})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+FactsPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("economy: POST %s: %w", FactsPath, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("economy: read POST %s: %w", FactsPath, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: POST %s: status %d", ErrUnexpectedAnswer, FactsPath, resp.StatusCode)
	}
	var out struct {
		Facts []experiments.EconomyFact `json:"facts"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Facts) != len(windows) {
		return nil, fmt.Errorf("%w: POST %s: %d facts for %d windows (%v)", ErrUnexpectedAnswer, FactsPath, len(out.Facts), len(windows), err)
	}
	return out.Facts, nil
}
