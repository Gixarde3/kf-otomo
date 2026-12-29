// The rules loader: matchmaking.rules from the live server manifest, read from Patch's
// internal listener with patch_matchmaker.key (03-matchmaker §8.1). It follows Session's
// loader (services/session/internal/rules/loader.go): it polls with an ETag, hash-checks
// the blob, and only a document that passes Parse replaces the last good one.
//
// Unlike Session's it has no compiled-in defaults, because team sizes and wait times are
// in no Go constant (§3). With no rules ever loaded, Current is nil and nothing forms.

package rules

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// The namespaces the loader reads. session.rules is only for checking lobby settings.
const (
	Namespace        = "matchmaking.rules"
	sessionNamespace = "session.rules"
)

// Poll results, the values of matchmaker_rules_polls_total{result}.
const (
	ResultNotModified = "not_modified" // 304: the release did not change
	ResultLoaded      = "loaded"       // new rules are in force
	ResultRejected    = "rejected"     // the document was bad; the last good rules stay
	ResultError       = "error"        // Patch could not be asked; the last good rules stay
)

const (
	pollTimeout      = 10 * time.Second
	maxDocumentBytes = 1 << 20
	releaseHeader    = "X-Otomo-Release"
)

// Loader follows one channel's matchmaking.rules. Build it with NewLoader.
type Loader struct {
	baseURL string
	channel string
	key     string
	client  *http.Client
	every   time.Duration
	log     *slog.Logger

	current atomic.Pointer[Rules]

	// Only Poll touches these, from one goroutine.
	etag   string // the manifest last dealt with, for If-None-Match
	loaded string // the two blobs' hashes in force

	polls   *prometheus.CounterVec
	release prometheus.Gauge
}

// NewLoader returns a Loader. key is the text of patch_matchmaker.key.
func NewLoader(baseURL, channel, key string, every time.Duration, log *slog.Logger) *Loader {
	return &Loader{
		baseURL: strings.TrimRight(baseURL, "/"), channel: channel, key: key, every: every, log: log,
		client: &http.Client{Timeout: pollTimeout},
		polls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "matchmaker_rules_polls_total",
			Help: "Polls of matchmaking.rules by result. A rejected document leaves the last good rules in force.",
		}, []string{"result"}),
		release: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "matchmaker_rules_release_id",
			Help: "The release the rules in force came from; 0 before the first load.",
		}),
	}
}

// Collectors are the loader's metrics, for the server's registry.
func (l *Loader) Collectors() []prometheus.Collector {
	return []prometheus.Collector{l.polls, l.release}
}

// Current returns the rules in force, or nil before the first good document.
func (l *Loader) Current() *Rules { return l.current.Load() }

// Run polls until ctx ends, starting at once.
func (l *Loader) Run(ctx context.Context) {
	t := time.NewTicker(l.every)
	defer t.Stop()
	for {
		l.Poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Poll asks Patch once and returns the result it counted.
func (l *Loader) Poll(ctx context.Context) string {
	result, err := l.poll(ctx)
	l.polls.WithLabelValues(result).Inc()
	if err != nil && ctx.Err() == nil {
		l.log.Warn("matchmaking.rules not loaded; the last good rules stay",
			slog.String("result", result), slog.Any("error", err))
	}
	return result
}

type manifestDoc struct {
	ReleaseID int64 `json:"release_id"`
	Config    map[string]struct {
		SHA256 string `json:"sha256"`
	} `json:"config"`
}

func (l *Loader) poll(ctx context.Context) (string, error) {
	body, hdr, status, err := l.get(ctx, "/internal/patch/server-manifest/"+l.channel, l.etag)
	if err != nil {
		return ResultError, err
	}
	if status == http.StatusNotModified {
		return ResultNotModified, nil
	}
	if status != http.StatusOK {
		return ResultError, fmt.Errorf("server manifest: status %d", status)
	}
	etag := hdr.Get("ETag")

	var m manifestDoc
	if err := json.Unmarshal(body, &m); err != nil {
		// Asking again with the same ETag gets the same bytes, so wait for the next release.
		l.etag = etag
		return ResultRejected, fmt.Errorf("server manifest: %w", err)
	}
	entry, ok := m.Config[Namespace]
	if !ok {
		// A release with no matchmaking rules leaves the last good ones in force: with no
		// defaults to fall back on, dropping them would stop every queue.
		l.etag = etag
		return ResultNotModified, nil
	}
	sessionSHA := m.Config[sessionNamespace].SHA256
	if both := entry.SHA256 + sessionSHA; both == l.loaded {
		l.etag = etag
		return ResultNotModified, nil
	}

	doc, err := l.blob(ctx, entry.SHA256)
	if err != nil {
		return resultOf(err), err
	}
	var lobby map[string][]string
	if sessionSHA != "" {
		raw, err := l.blob(ctx, sessionSHA)
		if err != nil {
			return resultOf(err), err
		}
		if lobby, err = lobbySettings(raw); err != nil {
			l.etag = etag
			return ResultRejected, err
		}
	}

	r, err := Parse(doc, lobby)
	l.etag = etag
	if err != nil {
		return ResultRejected, fmt.Errorf("release %d: %w", m.ReleaseID, err)
	}
	l.current.Store(r)
	l.loaded = entry.SHA256 + sessionSHA
	id := m.ReleaseID
	if parsed, err := strconv.ParseInt(hdr.Get(releaseHeader), 10, 64); err == nil && parsed > 0 {
		id = parsed
	}
	l.release.Set(float64(id))
	l.log.Info("matchmaking rules loaded", slog.Int64("release_id", id), slog.Int("pools", len(r.Pools)))
	return ResultLoaded, nil
}

// errHash is a blob that did not hash to its name. A torn read can come right on the next
// poll, so it is not remembered.
var errHash = errors.New("blob hash mismatch")

func resultOf(err error) string {
	if errors.Is(err, errHash) {
		return ResultRejected
	}
	return ResultError
}

func (l *Loader) blob(ctx context.Context, sha string) ([]byte, error) {
	doc, _, status, err := l.get(ctx, "/internal/patch/blob/"+sha, "")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("blob %s: status %d", sha, status)
	}
	sum := sha256.Sum256(doc)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, sha) {
		return nil, fmt.Errorf("blob %s hashes to %s: %w", sha, got, errHash)
	}
	return doc, nil
}

func (l *Loader) get(ctx context.Context, path, etag string) ([]byte, http.Header, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.baseURL+path, nil)
	if err != nil {
		return nil, nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+l.key)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes))
	if err != nil {
		return nil, nil, 0, err
	}
	return body, resp.Header, resp.StatusCode, nil
}
