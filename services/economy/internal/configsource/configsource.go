// Package configsource loads the economy's rule documents from Config and keeps them current.
//
// This is the loader design/24 §2.1 describes as EC-B4, in the shape the platform has: Config
// publishes a release per channel, and a server-side consumer reads the release's server-audience
// namespaces as one artefact (`GET /internal/config/channels/{ch}/bundle`, a deterministic
// gzipped tar). One request gives this service the release id, the digest and every document it
// reads — so its rules are never a mix of two releases, which four separate namespace reads could
// be.
//
// # Why a holder rather than a pointer
//
// A published release has to reach a running service without a restart, and it must reach it
// atomically: a shop that is half old and half new is worse than a shop that is one release
// behind. So the set is swapped as one value through an atomic pointer, and every operation
// snapshots it once at entry (store.Ledger.cur). A malformed release keeps the previous set and
// moves a metric: the service keeps serving what it last understood, which is the only behaviour
// an operator can reason about at 3am.
//
// # What it does not do
//
// It does not fall back to the environment when Config is down. A service that silently changes
// where its money rules come from is one whose balances become unexplainable; a failed boot is
// the honest answer, and /readyz reports the state afterwards.
package configsource

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/metrics"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// maxBundleBytes bounds what this service will read from Config. The platform's own ceiling is
// 512 MiB per bundle; the economy reads four small documents, so a bundle past this is a
// configuration mistake or something that is not a bundle at all.
const maxBundleBytes = 64 << 20

// maxMemberBytes bounds one namespace document, so a corrupted archive cannot make this service
// allocate its way out of memory before it decides the document is wrong.
const maxMemberBytes = 8 << 20

// memberPrefix is where Config puts a namespace document inside the archive: the namespace
// "economy.rules" is the member "config/economy.rules.json".
const memberPrefix = "config/"

// Holder is the current rule set. It is safe for concurrent use: reads take the pointer, and a
// reload replaces it in one step.
type Holder struct {
	current atomic.Pointer[rules.Set]
}

// Static returns a holder that never changes, for the environment source and for tests.
func Static(s *rules.Set) *Holder {
	h := &Holder{}
	h.Store(s)
	return h
}

// Set returns the rule set in force.
func (h *Holder) Set() *rules.Set {
	if h == nil {
		return nil
	}
	return h.current.Load()
}

// Store replaces the rule set.
func (h *Holder) Store(s *rules.Set) {
	if s != nil {
		h.current.Store(s)
	}
}

// Client fetches the channel bundle and keeps the holder current.
type Client struct {
	base    string
	channel string
	key     string
	http    *http.Client
	holder  *Holder
	log     *slog.Logger
	m       *metrics.Ledger

	// etag is the validator of the last bundle this process read. Only the refresh goroutine
	// and the start-up fetch touch it, and start-up finishes before the goroutine starts.
	etag string
}

// New builds a client for base (Config's internal listener), reading the service key from
// keyPath. The key file is read once, at start-up, so a missing or unreadable key is a container
// that refuses to start rather than every request failing later.
//
// Redirects are not followed: Config never answers one, so a 3xx comes from something in between,
// and following it would send the key to a server that is not the one configured.
func New(base, channel, keyPath string, holder *Holder, log *slog.Logger, m *metrics.Ledger) (*Client, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read the config service key %q: %w", keyPath, err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return nil, fmt.Errorf("the config service key %q is empty", keyPath)
	}
	return &Client{
		base:    strings.TrimRight(base, "/"),
		channel: channel,
		key:     key,
		holder:  holder,
		log:     log,
		m:       m,
		http: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Refresh fetches the channel's current bundle and swaps the rule set in if it changed.
//
// A 304 is the ordinary steady state and answers nil: nothing changed, nothing logged. A parse or
// validation failure keeps the previous set, records "failed" and returns the error — the caller
// logs it and carries on, because a bad release must not take a working economy down.
func (c *Client) Refresh(ctx context.Context) error {
	url := c.base + "/internal/config/channels/" + c.channel + "/bundle"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("build the bundle request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/gzip")
	if c.etag != "" {
		req.Header.Set("If-None-Match", c.etag)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		c.record("failed")
		return fmt.Errorf("fetch the config bundle: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusNotModified:
		c.record("unchanged")
		return nil
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		c.record("failed")
		return fmt.Errorf("config refused the service key (%d): the bundle route admits a service role, and this key is not one", resp.StatusCode)
	default:
		c.record("failed")
		return fmt.Errorf("config answered %d for %s", resp.StatusCode, url)
	}

	docs, err := readBundle(io.LimitReader(resp.Body, maxBundleBytes))
	if err != nil {
		c.record("failed")
		return err
	}

	release := resp.Header.Get("X-Otomo-Release")
	set, err := rules.Load(docs, release, "config")
	if err != nil {
		c.record("failed")
		return fmt.Errorf("release %s: %w", release, err)
	}

	c.holder.Store(set)
	c.etag = resp.Header.Get("ETag")
	c.m.ConfigRelease(release)
	c.record("applied")
	c.log.Info("economy rules loaded from config",
		slog.String("release", release),
		slog.String("channel", c.channel),
		slog.Int("currencies", len(set.Currencies())),
		slog.Int("offers", len(set.Offers())),
		slog.Int("pools", len(set.Pools())),
		slog.Int("tracks", len(set.Tracks())),
	)
	return nil
}

// Run refreshes once and then every interval until ctx is cancelled. A failed refresh is logged
// and retried on the next tick; the previous rule set stays in force, which is what keeps a bad
// publish from being an outage.
func (c *Client) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.Refresh(ctx); err != nil && ctx.Err() == nil {
				c.log.ErrorContext(ctx, "config refresh failed; keeping the rules already loaded",
					slog.Any("error", err))
			}
		}
	}
}

// record counts one refresh by result, and is what an alert on "the rules stopped updating" reads.
func (c *Client) record(result string) {
	if c.m != nil {
		c.m.ConfigLoad(result)
	}
}

// readBundle extracts the namespace documents this service reads from the archive, keyed by
// namespace name. Members it does not read are skipped without being read into memory.
//
// Every document is checked against the archive's own manifest elsewhere (Config builds it); this
// function's job is only to hand rules.Load the bytes under the names it knows, and to refuse an
// archive that is not one.
func readBundle(body io.Reader) (map[string][]byte, error) {
	gz, err := gzip.NewReader(body)
	if err != nil {
		return nil, fmt.Errorf("the bundle is not gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()

	wanted := map[string]bool{}
	for _, ns := range rules.Namespaces() {
		wanted[ns] = true
	}
	// The experiment definitions, so a price that is a variant point resolves against the
	// release it was published with (design/37 §10.3). Optional, and not one of the documents
	// Load requires.
	wanted[rules.NamespaceExperiments] = true

	out := map[string][]byte{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read the bundle: %w", err)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if !strings.HasPrefix(name, memberPrefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		ns := strings.TrimSuffix(strings.TrimPrefix(name, memberPrefix), ".json")
		if !wanted[ns] {
			continue
		}
		if hdr.Size > maxMemberBytes {
			return nil, fmt.Errorf("the %s document is %d bytes; this service reads at most %d", ns, hdr.Size, maxMemberBytes)
		}
		raw, err := io.ReadAll(io.LimitReader(tr, maxMemberBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read %s from the bundle: %w", ns, err)
		}
		out[ns] = raw
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the bundle carries none of the namespaces this service reads (%s)", strings.Join(rules.Namespaces(), ", "))
	}
	return out, nil
}

// ManifestRelease reads a release id out of a bundle manifest, for a caller that has the bytes
// rather than a response header. It is unused by the refresh path, which takes the header, and
// exists so a test can assert the two agree.
func ManifestRelease(body io.Reader) (string, error) {
	gz, err := gzip.NewReader(body)
	if err != nil {
		return "", err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return "", fmt.Errorf("the bundle has no manifest")
		}
		if err != nil {
			return "", err
		}
		if hdr.Name != "manifest.json" {
			continue
		}
		var manifest struct {
			ReleaseID int64 `json:"release_id"`
		}
		if err := json.NewDecoder(io.LimitReader(tr, 1<<20)).Decode(&manifest); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d", manifest.ReleaseID), nil
	}
}
