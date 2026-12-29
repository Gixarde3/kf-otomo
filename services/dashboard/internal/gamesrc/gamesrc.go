// Package gamesrc is the Dashboard's client for the two upstreams behind the game-server
// release view: the Allocator's per-server status read and Patch's channel manifest.
//
// The Allocator's internal API admits only service keys, so that client presents the
// Dashboard's own dashboard-role key, read once at start-up. Patch is read on its public
// listener with the caller's own staff token (like the audit feeds), never with a service
// key: ops' internal admin listener verifies no staff token, so the Dashboard does not
// talk to it. Keys and tokens are never logged or returned.
package gamesrc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// maxBodyBytes caps how much of an upstream answer is read. The pool is a small fixed
	// set and a manifest is small, so 1 MiB is generous.
	maxBodyBytes = 1 << 20
	// defaultTimeout keeps a zero-value timeout from hanging a request forever.
	defaultTimeout = 2 * time.Second
)

// Server is one game server as the Allocator's GET /internal/servers/status reports it.
// The four release strings and ReportedAt are nil until the server has reported.
type Server struct {
	ServerID            string     `json:"server_id"`
	InternalAddr        string     `json:"internal_addr"`
	State               string     `json:"state"`
	Transport           string     `json:"transport"`
	Capacity            int        `json:"capacity"`
	PlayersConnected    int        `json:"players_connected"`
	RegisteredAt        time.Time  `json:"registered_at"`
	LastHeartbeat       time.Time  `json:"last_heartbeat"`
	Build               *string    `json:"build"`
	ConfigRelease       *string    `json:"config_release"`
	DocsReleaseID       *string    `json:"docs_release_id"`
	DocsStagedReleaseID *string    `json:"docs_staged_release_id"`
	ReportedAt          *time.Time `json:"reported_at"`
}

// ReadKey reads a service key file: the file's text, trimmed, is the bearer token. It
// returns an error naming the path but never the contents.
func ReadKey(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read service key %q: %w", path, err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", fmt.Errorf("service key %q is empty", path)
	}
	return key, nil
}

// client is the shared shape of the two upstream clients.
type client struct {
	baseURL string
	key     string
	http    *http.Client
	timeout time.Duration
}

func newClient(baseURL, key string, hc *http.Client, timeout time.Duration) client {
	if hc == nil {
		hc = http.DefaultClient
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return client{baseURL: strings.TrimSuffix(baseURL, "/"), key: key, http: hc, timeout: timeout}
}

// get performs one bounded authenticated GET and decodes the JSON answer into dst. Errors
// never carry the request URL or the key.
func (c client) get(ctx context.Context, name, path, bearer string, dst any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("gamesrc %s: build request: %w", name, err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return fmt.Errorf("gamesrc %s: request failed: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("gamesrc %s: read response: %w", name, err)
	}
	if len(body) > maxBodyBytes {
		return fmt.Errorf("gamesrc %s: response body exceeds %d bytes", name, maxBodyBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Name: name, Status: resp.StatusCode}
	}
	// Unknown fields are tolerated: an upstream that grows a field must not blank the view.
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("gamesrc %s: decode response: %w", name, err)
	}
	return nil
}

// Allocator reads the Allocator's per-server status.
type Allocator struct{ c client }

// NewAllocator returns a client for the Allocator's internal listener at baseURL, using
// the dashboard-role service key.
func NewAllocator(baseURL, key string, hc *http.Client, timeout time.Duration) *Allocator {
	return &Allocator{c: newClient(baseURL, key, hc, timeout)}
}

// Servers returns every non-dead server, ordered by server_id (the Allocator's order).
func (a *Allocator) Servers(ctx context.Context) ([]Server, error) {
	var out struct {
		Servers []Server `json:"servers"`
	}
	if err := a.c.get(ctx, "allocator", "/internal/servers/status", a.c.key, &out); err != nil {
		return nil, err
	}
	if out.Servers == nil {
		out.Servers = []Server{}
	}
	return out.Servers, nil
}

// StatusError is an upstream answer other than 200. It carries no URL, key or token.
type StatusError struct {
	Name   string
	Status int
}

func (e *StatusError) Error() string { return fmt.Sprintf("gamesrc %s: HTTP %d", e.Name, e.Status) }

// ErrNoToken means the channel needs a staff token to read and the caller presented none.
var ErrNoToken = errors.New("gamesrc patch: a staff token is required to read this channel")

// Patch reads a channel's head release from Patch's public manifest route.
//
// The head is what a game server installs (its docs_release_id is the manifest's own
// release_id), so reading it from Patch compares like with like. dev and staging
// re-verify a staff bearer token on that route, and the Dashboard's own route is already
// staff-authenticated, so the caller's token is forwarded as it came; live is public and
// is read without one. The token goes to Patch and nowhere else, and it is never put in
// an error or a log line here.
type Patch struct{ c client }

// NewPatch returns a client for Patch's public listener at baseURL.
func NewPatch(baseURL string, hc *http.Client, timeout time.Duration) *Patch {
	return &Patch{c: newClient(baseURL, "", hc, timeout)}
}

// Head returns the release_id of channel's current manifest as a decimal string.
// GET {base}/patch/v1/{channel}/manifest, body field "release_id". token is the caller's
// staff bearer token; it is required for any channel but live and ignored for live. A
// missing token for a non-live channel is ErrNoToken without a request being made.
func (p *Patch) Head(ctx context.Context, channel, token string) (releaseID string, found bool, err error) {
	if !validChannel(channel) {
		return "", false, fmt.Errorf("gamesrc patch: unknown channel %q", channel)
	}
	bearer := ""
	if channel != "live" {
		if token == "" {
			return "", false, ErrNoToken
		}
		bearer = token
	}
	var out struct {
		ReleaseID json.Number `json:"release_id"`
	}
	if err := p.c.get(ctx, "patch", "/patch/v1/"+channel+"/manifest", bearer, &out); err != nil {
		return "", false, err
	}
	id := out.ReleaseID.String()
	if _, perr := strconv.ParseInt(id, 10, 64); perr != nil {
		// A manifest with no usable release id is not a head to compare with.
		return "", false, nil
	}
	return id, true, nil
}

func validChannel(channel string) bool {
	return channel == "dev" || channel == "staging" || channel == "live"
}
