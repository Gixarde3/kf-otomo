package authclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/otomo-live/otomo/services/session/internal/experiments"
)

// LoginFactsPath is Auth's internal route for the experiment metrics job (design/37 §11.2):
// successful sign-ins per player window.
const LoginFactsPath = "/internal/auth/experiment-facts/logins"

// CountLogins asks Auth how many successful sign-ins each window holds, in order. It is the
// metrics job's source for the retention and session metrics.
func (c *Client) CountLogins(ctx context.Context, windows []experiments.FactWindow) ([]int64, error) {
	if c == nil || c.base == "" || c.key == "" {
		return nil, ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	body, err := json.Marshal(map[string]any{"windows": windows})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+LoginFactsPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("authclient: POST %s: %w", LoginFactsPath, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("authclient: read POST %s: %w", LoginFactsPath, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: POST %s: status %d", ErrUnexpectedAnswer, LoginFactsPath, resp.StatusCode)
	}
	var out struct {
		Counts []int64 `json:"counts"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Counts) != len(windows) {
		return nil, fmt.Errorf("%w: POST %s: %d counts for %d windows (%v)", ErrUnexpectedAnswer, LoginFactsPath, len(out.Counts), len(windows), err)
	}
	return out.Counts, nil
}
