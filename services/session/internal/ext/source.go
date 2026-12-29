// The extension loader: ext.session.player from the live server manifest, read the way the
// session.rules loader reads its document (internal/rules/loader.go) and the way session's
// rank ladder is read (internal/rank/source.go).
//
// It is a third loader rather than a third use of one of those because the three documents
// answer different questions and fail differently: the rules loader parses sections over a
// compiled-in default, the rank loader a ladder, this one compiles a JSON Schema that then
// judges every write. Teaching one loader about all three would mean telling it, per
// call, which document each caller meant. The mechanism is the same one: Patch's server
// manifest, the blob by its SHA-256, a 304 when nothing changed, and the compiled-in
// default until the first good document and through any failure.
//
// Default means "no extensions declared", and that is a refusal rather than a licence: an
// instance that has published nothing stores no extension field, and a write carrying one
// is rejected. Keep-last-good therefore never loosens validation — a rejected release
// leaves the previous schema in force, not an empty one.

package ext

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

// Poll results, the values of session_ext_polls_total{result}. They are the same four
// outcomes the rules and rank loaders report, so one dashboard query reads all three.
const (
	ResultNotModified = "not_modified" // 304: the release did not change
	ResultLoaded      = "loaded"       // a new document is in force, or the default after one
	ResultRejected    = "rejected"     // the document was bad; the last good one stays
	ResultError       = "error"        // Patch could not be asked; the last good one stays
)

// Loader is a Source that follows the ext.session.player document of one channel's
// current release. It starts on Default and only ever replaces it with a document that
// passed Parse, so Current is always usable: a bad document, a hash mismatch or Patch
// being down all leave the last good document in force.
type Loader struct {
	baseURL string
	channel string
	key     string
	client  *http.Client
	every   time.Duration
	log     *slog.Logger

	// onDocument, when set, is called after a new document is in force, outside the lock.
	// That is where index reconciliation hangs: a declaration that changes should be acted
	// on once, when it changes, rather than on every poll.
	onDocument func(context.Context, *Document)

	current atomic.Pointer[Document]

	mu      sync.Mutex // guards etag, loaded and dirty across polls
	etag    string     // the manifest last dealt with, for If-None-Match
	loaded  string     // sha256 of the document in force, "" for the default
	dirty   bool       // a document was applied since onDocument last ran
	polls   *prometheus.CounterVec
	release prometheus.Gauge
	indexes prometheus.Gauge
}

// LoaderConfig is what NewLoader needs. Key is the text of patch_session.key, the same
// service key the session.rules and session.rank loaders present.
type LoaderConfig struct {
	PatchURL   string
	Channel    string
	Key        string
	Interval   time.Duration
	Client     *http.Client
	Log        *slog.Logger
	OnDocument func(context.Context, *Document)
}

// NewLoader returns a Loader serving Default until its first successful poll.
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
		baseURL:    strings.TrimRight(cfg.PatchURL, "/"),
		channel:    cfg.Channel,
		key:        cfg.Key,
		client:     client,
		every:      cfg.Interval,
		log:        log,
		onDocument: cfg.OnDocument,
		polls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "session_ext_polls_total",
			Help: "Polls of the ext.session.player document, by result (not_modified, loaded, rejected, error).",
		}, []string{"result"}),
		release: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "session_ext_release_id",
			Help: "The release whose ext.session.player is in force; 0 while on the compiled-in default.",
		}),
		indexes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "session_ext_declared_indexes",
			Help: "Indexes the ext.session.player document in force declares.",
		}),
	}
	for _, r := range []string{ResultNotModified, ResultLoaded, ResultRejected, ResultError} {
		l.polls.WithLabelValues(r)
	}
	l.current.Store(Default())
	return l
}

// Current returns the document in force.
func (l *Loader) Current() *Document { return l.current.Load() }

// Collectors returns the loader's metrics, for the service's registry.
func (l *Loader) Collectors() []prometheus.Collector {
	return []prometheus.Collector{l.polls, l.release, l.indexes}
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
	result := l.pollLocked(ctx)
	doc, changed := l.current.Load(), l.dirty
	l.dirty = false
	l.mu.Unlock()

	// Outside the lock: reconciliation talks to Postgres, and a poll's readers must not
	// wait on it. A failed reconcile is logged and retried on the next change; it must
	// never make the document unusable, because validation does not depend on an index.
	if changed && l.onDocument != nil {
		l.onDocument(ctx, doc)
	}
	return result
}

// pollLocked is Poll with l.mu already held.
func (l *Loader) pollLocked(ctx context.Context) string {
	result, err := l.poll(ctx)
	l.polls.WithLabelValues(result).Inc()
	switch result {
	case ResultRejected:
		l.log.Warn("ext.session.player rejected; keeping the last good document", slog.Any("error", err))
	case ResultError:
		if ctx.Err() == nil {
			l.log.Warn("ext.session.player could not be fetched; keeping the last good document", slog.Any("error", err))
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
	// The release whose document is in force, counted whether or not it carries one.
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
		// The release carries no ext.session.player: nothing is declared, so nothing is
		// accepted. Falling back to the default from a published document is a change,
		// and it is reported as one.
		l.etag = etag
		if l.loaded != "" {
			l.apply(Default(), "")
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

	d, err := Parse(doc)
	l.etag = etag
	if err != nil {
		return ResultRejected, fmt.Errorf("blob %s: %w", entry.SHA256, err)
	}
	l.apply(d, entry.SHA256)
	return ResultLoaded, nil
}

// apply puts d in force. A "" sha means d is the default.
func (l *Loader) apply(d *Document, sha string) {
	l.current.Store(d)
	l.loaded = sha
	l.dirty = true
	l.indexes.Set(float64(len(d.Indexes())))
	l.log.Info("ext.session.player in force",
		slog.String("sha256", sha),
		slog.Int("indexes", len(d.Indexes())))
}

// applyRelease records the release the document came from, for the gauge.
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

// Source is where a handler reads the document in force. It is an interface for the same
// reason rank.Source is: the compiled-in default is a valid answer, so a Session without a
// Patch key still validates, it just validates against "nothing is declared".
type Source interface {
	Current() *Document
}

// Static is a Source that always returns the same document: the compiled-in default until
// the loader has read a release, and a pinned document in tests.
type Static struct {
	D *Document
}

// Current returns the fixed document, or Default when none was given.
func (s Static) Current() *Document {
	if s.D == nil {
		return Default()
	}
	return s.D
}
