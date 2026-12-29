// The experiments loader: the `experiments` namespace (design/37) from the live server
// manifest, read the way the session.rank loader reads its document (internal/rank/source.go).
// Session serves a player their variants from it (design/37 §10) and the metrics job reads
// which experiments to compute.

package experiments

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

	"github.com/otomo-live/otomo/services/session/internal/experiment"
)

// Namespace is the Config namespace the loader reads.
const Namespace = experiment.Namespace

// Snapshot is the definitions in force and the release they came with. The zero value (no
// experiments) is what Session serves before Patch answers and when a release carries none.
type Snapshot struct {
	Doc       experiment.Document
	ReleaseID int64

	elig eligibilities // the compiled eligibility expressions (serving.go)
}

// Source is where the API reads the definitions. *Loader implements it.
type Source interface {
	Current() *Snapshot
}

// Static is a Source that always returns the same snapshot, for tests and a Session with no
// Patch key.
type Static struct{ S *Snapshot }

// Current returns the fixed snapshot, or an empty one.
func (s Static) Current() *Snapshot {
	if s.S == nil {
		return &Snapshot{}
	}
	return s.S
}

// Parse reads an `experiments` document. Config has validated it against the schema and the
// namespace rule before it could be published, so this only refuses what cannot be read.
func Parse(doc []byte) (experiment.Document, error) {
	var d experiment.Document
	if err := json.Unmarshal(doc, &d); err != nil {
		return experiment.Document{}, fmt.Errorf("experiments: %w", err)
	}
	return d, nil
}

// ReleaseHeader carries a release_id on the server manifest, as it does for session.rules.
const ReleaseHeader = "X-Otomo-Release"

// maxDocumentBytes caps what the loader reads from Patch: the namespace holds at most 100
// experiments.
const maxDocumentBytes = 1 << 20

// Poll results, the values of session_experiments_polls_total{result}. They are the same four
// outcomes the rules loader reports, so one dashboard query reads both.
const (
	ResultNotModified = "not_modified" // 304: the release did not change
	ResultLoaded      = "loaded"       // new definitions are in force, or none after some
	ResultRejected    = "rejected"     // the document was bad; the last good definitions stay
	ResultError       = "error"        // Patch could not be asked; the last good definitions stay
)

// Loader is a Source that follows the experiments document of one channel's current
// release. It starts with no experiments and only ever replaces them with definitions that
// passed Parse, so Current is always usable: a bad document, a hash mismatch or Patch
// being down all leave the last good definitions in force.
type Loader struct {
	baseURL string
	channel string
	key     string
	client  *http.Client
	every   time.Duration
	log     *slog.Logger

	current atomic.Pointer[Snapshot]

	mu        sync.Mutex // guards etag and loaded across polls
	etag      string     // the manifest last dealt with, for If-None-Match
	loaded    string     // sha256 of the document in force, "" for none
	releaseID int64      // the release the last manifest belonged to
	polls     *prometheus.CounterVec
	release   prometheus.Gauge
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

// NewLoader returns a Loader serving no experiments until its first successful poll.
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
			Name: "session_experiments_polls_total",
			Help: "Polls of the experiments document, by result (not_modified, loaded, rejected, error).",
		}, []string{"result"}),
		release: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "session_experiments_release_id",
			Help: "The release whose experiments are in force; 0 before Patch has answered.",
		}),
	}
	for _, r := range []string{ResultNotModified, ResultLoaded, ResultRejected, ResultError} {
		l.polls.WithLabelValues(r)
	}
	l.current.Store(&Snapshot{})
	return l
}

// Current returns the definitions in force.
func (l *Loader) Current() *Snapshot { return l.current.Load() }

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
		l.log.Warn("experiments rejected; keeping the last good definitions", slog.Any("error", err))
	case ResultError:
		if ctx.Err() == nil {
			l.log.Warn("experiments could not be fetched; keeping the last good definitions", slog.Any("error", err))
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
	// The release the manifest belongs to, counted whether or not it carries definitions.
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
		// The release carries no experiments document: none are served.
		l.etag = etag
		if l.loaded != "" || l.current.Load().ReleaseID != l.releaseID {
			l.apply(&Snapshot{ReleaseID: l.releaseID}, "")
			return ResultLoaded, nil
		}
		return ResultNotModified, nil
	}
	if entry.SHA256 == l.loaded {
		// The same definitions in a later release: only the release they are served under
		// moved.
		l.etag = etag
		if cur := l.current.Load(); cur.ReleaseID != l.releaseID {
			l.current.Store(&Snapshot{Doc: cur.Doc, ReleaseID: l.releaseID})
		}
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
	l.apply(&Snapshot{Doc: d, ReleaseID: l.releaseID}, entry.SHA256)
	return ResultLoaded, nil
}

// apply puts s in force. A "" sha means the release carries no definitions.
func (l *Loader) apply(s *Snapshot, sha string) {
	l.current.Store(s)
	l.loaded = sha
	l.log.Info("experiments in force",
		slog.String("sha256", sha),
		slog.Int64("release_id", s.ReleaseID),
		slog.Int("experiments", len(s.Doc.Experiments)))
}

// applyRelease records the release the manifest belongs to, for the gauge and the snapshot.
func (l *Loader) applyRelease(release int64) {
	l.releaseID = release
	l.release.Set(float64(release))
}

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
