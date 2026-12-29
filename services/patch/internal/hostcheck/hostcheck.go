// Package hostcheck answers the one question a player's replay upload turns on: was this player
// the host of that match, and who was in it?
//
// Patch does not own either fact, so it asks the services that do, with a key each service
// minted for Patch alone (D4): the Allocator chose the host of a peer-hosted room, and the
// Matchmaker formed the roster. Both lookups are read-only and about one match. Neither answer
// is cached: the cost is two small requests per upload, and a cache would have to be
// invalidated by a host change it would never hear about.
//
// Nothing here follows a redirect or accepts an unbounded body, because the base URLs are
// operator configuration and the answers are small JSON documents.
package hostcheck

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ErrNoMatch: the service never held that match (404).
var ErrNoMatch = errors.New("hostcheck: no such match")

// ErrNotP2P: the match is not on a peer-hosted room (409), so no player hosted it.
var ErrNotP2P = errors.New("hostcheck: the match is not peer-hosted")

// ErrUnavailable: the service could not answer (transport error, 5xx, 401/403 from a missing or
// wrong key, or a body that is not what the contract says). The caller refuses the upload with a
// retryable error rather than accepting it unchecked.
var ErrUnavailable = errors.New("hostcheck: the service could not answer")

const (
	maxBody     = 1 << 20
	minKeyBytes = 32
)

// Info is what the Allocator says about one match.
type Info struct {
	MatchID      string     `json:"match_id"`
	Transport    string     `json:"transport"`
	HostPlayerID string     `json:"host_player_id"`
	Status       string     `json:"status"`
	Room         string     `json:"room"`
	CreatedAt    time.Time  `json:"created_at"`
	EndedAt      *time.Time `json:"ended_at"`
}

// Checker is what the upload handler needs; *Client is the HTTP implementation and a test
// substitutes its own.
type Checker interface {
	// Host returns the Allocator's record of who hosted the match.
	Host(ctx context.Context, matchID string) (Info, error)
	// Players returns the player ids the Matchmaker formed the match with.
	Players(ctx context.Context, matchID string) ([]string, error)
}

// Client is the HTTP Checker.
type Client struct {
	allocatorURL  string
	allocatorKey  string
	matchmakerURL string
	matchmakerKey string
	http          *http.Client
}

// NewClient reads both key files and returns a Client. Every problem is reported at once and
// key material never appears in an error.
func NewClient(allocatorURL, allocatorKeyFile, matchmakerURL, matchmakerKeyFile string) (*Client, error) {
	var problems []string
	base := func(name, raw string) string {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			problems = append(problems, fmt.Sprintf("%s %q is not an absolute http(s) URL", name, raw))
			return ""
		}
		return strings.TrimRight(raw, "/")
	}
	key := func(name, path string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			problems = append(problems, fmt.Sprintf("read %s %q: %v", name, path, err))
			return ""
		}
		text := strings.TrimRight(strings.TrimSpace(string(raw)), "=")
		decoded, err := base64.RawURLEncoding.DecodeString(text)
		if err != nil || len(decoded) < minKeyBytes {
			problems = append(problems, fmt.Sprintf("%s %q is not a base64url key of at least %d bytes", name, path, minKeyBytes))
			return ""
		}
		return text
	}
	c := &Client{
		allocatorURL:  base("PATCH_ALLOCATOR_URL", allocatorURL),
		allocatorKey:  key("PATCH_ALLOCATOR_KEY_FILE", allocatorKeyFile),
		matchmakerURL: base("PATCH_MATCHMAKER_URL", matchmakerURL),
		matchmakerKey: key("PATCH_MATCHMAKER_KEY_FILE", matchmakerKeyFile),
		http: &http.Client{
			Timeout: 5 * time.Second,
			// A redirect would carry the service key to wherever it points.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if len(problems) > 0 {
		return nil, errors.New("invalid host check configuration: " + strings.Join(problems, "; "))
	}
	return c, nil
}

// Host asks the Allocator who hosted matchID.
func (c *Client) Host(ctx context.Context, matchID string) (Info, error) {
	var info Info
	status, err := c.get(ctx, c.allocatorURL+"/internal/matches/"+url.PathEscape(matchID)+"/host", c.allocatorKey, &info)
	switch {
	case err != nil:
		return Info{}, err
	case status == http.StatusNotFound:
		return Info{}, ErrNoMatch
	case status == http.StatusConflict:
		return Info{}, ErrNotP2P
	case status != http.StatusOK:
		return Info{}, fmt.Errorf("%w: allocator answered %d", ErrUnavailable, status)
	}
	// The answer must be about the match that was asked for, on a peer-hosted room. Anything else
	// is a service that is wrong or a misrouted reply, and an upload is never accepted on it.
	if info.HostPlayerID == "" || !strings.EqualFold(info.MatchID, matchID) || info.Transport != "p2p_host" {
		return Info{}, fmt.Errorf("%w: allocator's answer is not a host for this match", ErrUnavailable)
	}
	return info, nil
}

// Players asks the Matchmaker who was in matchID.
func (c *Client) Players(ctx context.Context, matchID string) ([]string, error) {
	var body struct {
		PlayerIDs []string `json:"player_ids"`
	}
	status, err := c.get(ctx, c.matchmakerURL+"/internal/matchmaker/matches/"+url.PathEscape(matchID)+"/players", c.matchmakerKey, &body)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return nil, ErrNoMatch
	case status != http.StatusOK:
		return nil, fmt.Errorf("%w: matchmaker answered %d", ErrUnavailable, status)
	}
	return body.PlayerIDs, nil
}

// get performs one authenticated GET and decodes a 200 body into out. Any other status is
// returned for the caller to interpret; the body is not read for it.
func (c *Client) get(ctx context.Context, rawURL, key string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return resp.StatusCode, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out); err != nil {
		return 0, fmt.Errorf("%w: undecodable answer: %v", ErrUnavailable, err)
	}
	return resp.StatusCode, nil
}
