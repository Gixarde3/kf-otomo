// Package privacy runs a player's export and erasure across every service that holds data
// about them (design/41-player-data-rights.md).
//
// Each service answers for itself on its internal listener, with the same two routes:
//
//	GET    /internal/<service>/subjects/{player_id}   export: one JSON section
//	DELETE /internal/<service>/subjects/{player_id}   erase: what was deleted or anonymised
//
// Session presents <service>_session.key on both. Session's own data is a subject too, served
// in-process. The Worker here claims a due request from the store, calls each service in the
// request's order, records each answer as the step's outcome (the audit of what that service
// did), and finishes the request with the export bundle when it is an export.
package privacy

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

	"uuid"
)

// Subject is one service's half of a request.
type Subject interface {
	// Export returns the service's section: the JSON document its export route answers.
	Export(ctx context.Context, player uuid.UUID) (json.RawMessage, error)
	// Erase removes or anonymises the player's data and returns what it did. It must be
	// idempotent: a resumed request may call it twice.
	Erase(ctx context.Context, player uuid.UUID) (json.RawMessage, error)
}

// ErrNotConfigured is a subject this deployment has no URL or key for. The step is recorded
// as skipped, with the reason, so the audit says plainly that a service was not asked.
var ErrNotConfigured = errors.New("privacy: the service is not configured on this deployment")

// maxAnswer bounds one service's answer. An export section is bounded by the service (it
// caps each table); this is the backstop that keeps a broken proxy from filling memory.
const maxAnswer = 64 << 20

// HTTPSubject calls one service's subject routes.
type HTTPSubject struct {
	name    string
	base    string
	key     string
	timeout time.Duration
	http    *http.Client
}

// NewHTTPSubject returns the subject for service name at baseURL (its internal listener),
// presenting key. An empty baseURL or key makes every call ErrNotConfigured.
func NewHTTPSubject(name, baseURL, key string, timeout time.Duration, c *http.Client) *HTTPSubject {
	if c == nil {
		c = &http.Client{}
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &HTTPSubject{name: name, base: strings.TrimRight(baseURL, "/"), key: strings.TrimSpace(key), timeout: timeout, http: c}
}

// Export calls GET /internal/<name>/subjects/{player_id}.
func (s *HTTPSubject) Export(ctx context.Context, player uuid.UUID) (json.RawMessage, error) {
	return s.call(ctx, http.MethodGet, player)
}

// Erase calls DELETE /internal/<name>/subjects/{player_id}.
func (s *HTTPSubject) Erase(ctx context.Context, player uuid.UUID) (json.RawMessage, error) {
	return s.call(ctx, http.MethodDelete, player)
}

func (s *HTTPSubject) call(ctx context.Context, method string, player uuid.UUID) (json.RawMessage, error) {
	if s == nil || s.base == "" || s.key == "" {
		return nil, ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	path := "/internal/" + s.name + "/subjects/" + url.PathEscape(player.String())
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set("Accept", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return nil, fmt.Errorf("%s %s: read: %w", method, path, err)
	}
	if len(body) > maxAnswer {
		return nil, fmt.Errorf("%s %s: answer over %d bytes", method, path, maxAnswer)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s %s: %s answered %d: %s", method, path, s.name, resp.StatusCode, snippet(body))
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("%s %s: %s answered something that is not JSON", method, path, s.name)
	}
	return json.RawMessage(body), nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
