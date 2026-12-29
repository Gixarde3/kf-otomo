// The rules loader: chat.rules from the live server manifest, read from Patch's internal
// listener with patch_chat.key. It follows the matchmaker's loader
// (services/matchmaker/internal/rules/loader.go), which followed Session's: poll with an
// ETag, hash-check the blob, and only a document that passes Parse replaces the last good
// one.
//
// There are no compiled-in defaults, and that is the point: with no rules ever loaded
// Current is nil and every send is refused with not_configured. A service with a guessed
// default length and a guessed default attachment set would be enforcing a policy nobody
// chose, and the guess would only ever be noticed after it had refused or allowed something.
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

// Namespace is the document this loader reads.
const Namespace = "chat.rules"

// Poll results, the values of chat_rules_polls_total{result}.
const (
	ResultNotModified = "not_modified"
	ResultLoaded      = "loaded"
	ResultRejected    = "rejected"
	ResultError       = "error"
)

const (
	pollTimeout      = 10 * time.Second
	maxDocumentBytes = 1 << 20
	releaseHeader    = "X-Otomo-Release"
)

// Loader follows one channel's chat.rules. Build it with NewLoader.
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
	loaded string // the hash of the blob in force

	polls   *prometheus.CounterVec
	release prometheus.Gauge
}

// NewLoader returns a Loader. key is the text of patch_chat.key.
func NewLoader(baseURL, channel, key string, every time.Duration, log *slog.Logger) *Loader {
	return &Loader{
		baseURL: strings.TrimRight(baseURL, "/"), channel: channel, key: key, every: every, log: log,
		client: &http.Client{Timeout: pollTimeout},
		polls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "chat_rules_polls_total",
			Help: "Polls of chat.rules by result. A rejected document leaves the last good rules in force.",
		}, []string{"result"}),
		release: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "chat_rules_release_id",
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
		l.log.Warn("chat.rules not loaded; the last good rules stay",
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
		// A release with no chat rules leaves the last good ones in force. With no defaults
		// to fall back on, dropping them would refuse every send.
		l.etag = etag
		return ResultNotModified, nil
	}
	if entry.SHA256 == l.loaded {
		l.etag = etag
		return ResultNotModified, nil
	}

	doc, err := l.blob(ctx, entry.SHA256)
	if err != nil {
		return resultOf(err), err
	}
	r, err := Parse(doc)
	l.etag = etag
	if err != nil {
		return ResultRejected, fmt.Errorf("release %d: %w", m.ReleaseID, err)
	}
	l.current.Store(r)
	l.loaded = entry.SHA256
	id := m.ReleaseID
	if parsed, err := strconv.ParseInt(hdr.Get(releaseHeader), 10, 64); err == nil && parsed > 0 {
		id = parsed
	}
	l.release.Set(float64(id))
	l.log.Info("chat rules loaded",
		slog.Int64("release_id", id),
		slog.Int("max_length", r.MaxLength),
		slog.Int("attachments", len(r.Attachments.Items)),
		slog.Int("ng_words", len(r.NGWords)))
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
