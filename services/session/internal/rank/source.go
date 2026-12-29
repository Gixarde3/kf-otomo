// The rank loader: session.rank from the live server manifest, read the way the
// session.rules loader reads its document (internal/rules/loader.go).
//
// It is a second loader rather than a second use of that one because the two documents have
// different shapes and different failure rules — the rules loader parses sections over a
// compiled-in default, this one a ladder — and because a loader that answered two unrelated
// questions would have to be told which document each caller meant. The mechanism is the
// same one: Patch's server manifest, the blob by its SHA-256, a 304 when nothing changed,
// and the compiled-in defaults until the first good document and through any failure.

package rank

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
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// ReleaseHeader carries a release_id on the server manifest, as it does for session.rules.
const ReleaseHeader = "X-Otomo-Release"

// maxDocumentBytes caps what the loader reads from Patch. A ladder is a few hundred bytes.
const maxDocumentBytes = 1 << 20

// Poll results, the values of session_rank_polls_total{result}. They are the same four
// outcomes the rules loader reports, so one dashboard query reads both.
const (
	ResultNotModified = "not_modified" // 304: the release did not change
	ResultLoaded      = "loaded"       // a new ladder is in force, or the defaults after one
	ResultRejected    = "rejected"     // the document was bad; the last good ladder stays
	ResultError       = "error"        // Patch could not be asked; the last good ladder stays
)

// Loader is a Source that follows the session.rank document of one channel's current
// release. It starts on Defaults and only ever replaces them with a ladder that passed
// Parse, so Current is always a usable table: a bad document, a hash mismatch or Patch
// being down all leave the last good ladder in force.
type Loader struct {
	baseURL string
	channel string
	key     string
	client  *http.Client
	every   time.Duration
	log     *slog.Logger

	current atomic.Pointer[Table]

	mu      sync.Mutex // guards etag and loaded across polls
	etag    string     // the manifest last dealt with, for If-None-Match
	loaded  string     // sha256 of the document in force, "" for the defaults
	polls   *prometheus.CounterVec
	release prometheus.Gauge
}

// LoaderConfig is what NewLoader needs. Key is the text of patch_session.key, the same
// service key the session.rules loader presents.
type LoaderConfig struct {
	PatchURL string
	Channel  string
	Key      string
	Interval time.Duration
	Client   *http.Client
	Log      *slog.Logger
}

// NewLoader returns a Loader serving Defaults until its first successful poll.
func NewLoader(cfg LoaderConfig) *Loader {
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	l := &Loader{
		baseURL: strings.TrimRight(cfg.PatchURL, "/"),
		channel: cfg.Channel,
		key:     cfg.Key,
		client:  client,
		every:   cfg.Interval,
		log:     log,
		polls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "session_rank_polls_total",
			Help: "Polls of the session.rank document, by result (not_modified, loaded, rejected, error).",
		}, []string{"result"}),
		release: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "session_rank_release_id",
			Help: "The release whose session.rank is in force; 0 while on the compiled-in defaults.",
		}),
	}
	for _, r := range []string{ResultNotModified, ResultLoaded, ResultRejected, ResultError} {
		l.polls.WithLabelValues(r)
	}
	l.current.Store(Defaults())
	return l
}

// Current returns the ladder in force.
func (l *Loader) Current() *Table { return l.current.Load() }

// Collectors returns the loader's metrics, for the service's registry.
func (l *Loader) Collectors() []prometheus.Collector {
	return []prometheus.Collector{l.polls, l.release}
}

// Run polls once at once and then every Interval until ctx ends.
func (l *Loader) Run(ctx context.Context) {
	l.Poll(ctx)
	t := time.NewTicker(l.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.Poll(ctx)
		}
	}
}

// manifestDoc is the part of the server manifest the loader reads.
type manifestDoc struct {
	ReleaseID int64 `json:"release_id"`
	Config    map[string]struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	} `json:"config"`
}

// Poll asks Patch for the server manifest once and applies what it finds. It returns the
// result it counted.
func (l *Loader) Poll(ctx context.Context) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pollLocked(ctx)
}

// pollLocked is Poll with l.mu already held.
func (l *Loader) pollLocked(ctx context.Context) string {
	result, err := l.poll(ctx)
	l.polls.WithLabelValues(result).Inc()
	switch result {
	case ResultRejected:
		l.log.Warn("session.rank rejected; keeping the last good ladder", slog.Any("error", err))
	case ResultError:
		if ctx.Err() == nil {
			l.log.Warn("session.rank could not be fetched; keeping the last good ladder", slog.Any("error", err))
		}
	}
	return result
}

func (l *Loader) poll(ctx context.Context) (string, error) {
	body, hdr, status, err := l.get(ctx, "/internal/patch/server-manifest/"+l.channel, l.etag)
	if err != nil {
		return ResultError, err
	}
	etag := hdr.Get("ETag")
	if status == http.StatusNotModified {
		return ResultNotModified, nil
	}

	var m manifestDoc
	jsonErr := json.Unmarshal(body, &m)
	// The release whose ladder is in force, counted whether or not it carries one.
	if id, err := strconv.ParseInt(hdr.Get(ReleaseHeader), 10, 64); err == nil && id > 0 {
		l.applyRelease(id)
	} else if jsonErr == nil && m.ReleaseID > 0 {
		l.applyRelease(m.ReleaseID)
	}
	if jsonErr != nil {
		// The manifest itself is broken; asking again with the same ETag gets the same
		// bytes, so remember it and wait for the next release.
		l.etag = etag
		return ResultRejected, fmt.Errorf("server manifest: %w", jsonErr)
	}

	entry, ok := m.Config[Namespace]
	if !ok {
		// The release carries no session.rank: the compiled-in defaults are the policy.
		l.etag = etag
		if l.loaded != "" {
			l.apply(Defaults(), "")
			return ResultLoaded, nil
		}
		return ResultNotModified, nil
	}
	if entry.SHA256 == l.loaded {
		l.etag = etag
		return ResultNotModified, nil
	}

	doc, _, status, err := l.get(ctx, "/internal/patch/blob/"+entry.SHA256, "")
	if err != nil {
		return ResultError, err
	}
	if status != http.StatusOK {
		return ResultError, fmt.Errorf("blob %s: status %d", entry.SHA256, status)
	}
	sum := sha256.Sum256(doc)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, entry.SHA256) {
		// Not remembered: a torn read could come right on the next poll.
		return ResultRejected, fmt.Errorf("blob %s hashes to %s", entry.SHA256, got)
	}

	t, err := Parse(doc)
	l.etag = etag
	if err != nil {
		return ResultRejected, fmt.Errorf("blob %s: %w", entry.SHA256, err)
	}
	l.apply(t, entry.SHA256)
	return ResultLoaded, nil
}

// apply puts t in force. A "" sha means t is the defaults.
func (l *Loader) apply(t *Table, sha string) {
	l.current.Store(t)
	l.loaded = sha
	l.log.Info("session.rank in force",
		slog.String("sha256", sha),
		slog.Int("tiers", len(t.tiers)),
		slog.Any("rule_types", t.ruleTypes))
}

// applyRelease records the release the ladder came from, for the gauge.
func (l *Loader) applyRelease(release int64) { l.release.Set(float64(release)) }

// get fetches path from Patch's internal listener with the service key. A 304 or 200 is
// returned with its body and headers; any other status is an error.
func (l *Loader) get(ctx context.Context, path, ifNoneMatch string) ([]byte, http.Header, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.baseURL+path, nil)
	if err != nil {
		return nil, nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+l.key)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, nil, 0, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotModified:
		return nil, resp.Header, resp.StatusCode, nil
	case http.StatusOK:
	default:
		return nil, nil, resp.StatusCode, fmt.Errorf("GET %s: status %d", path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes+1))
	if err != nil {
		return nil, nil, 0, err
	}
	if len(body) > maxDocumentBytes {
		return nil, nil, 0, errors.New("response larger than " + fmt.Sprint(maxDocumentBytes) + " bytes")
	}
	return body, resp.Header, resp.StatusCode, nil
}
