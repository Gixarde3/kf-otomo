// Package reconcile keeps ops_update_cache equal to what Patch has loaded
// (design/25-ops-gates.md).
//
// Two loops feed one apply. A watch per channel long-polls Patch and hears of a release as
// soon as Patch loads it: that is how Config's release notification reaches ops, because
// the notification is on Config's database and ops may not connect to it (R43, COM-6). A
// poll every OPS_RECONCILE_INTERVAL then compares each channel again, and a mismatch it
// finds is one the watch missed, which is what the drift metric counts (R44). A dropped
// notification becomes a metric, not an outage.
//
// A failed fetch changes nothing: the row stays, so the snapshot keeps saying what it
// said, and a Patch outage cannot reopen a closed gate (R45).
//
// With several copies of ops, only one reconciles at a time (Reconciler.Exclusive, an
// advisory lock in ops' database). Each copy's held map was private, so a copy that last
// heard an older release, or asked a Patch copy that had not loaded the new one yet,
// could write the older release back and flap the update gate (design/38-replica-audit.md,
// ops). The map is not shared: it is derived from the cache at the start of every term
// (seed), and while a term lasts only its holder writes the cache, so the map stays equal
// to the rows.
package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// Channels are the channels ops caches, the CHECK on ops_update_cache.channel.
var Channels = []string{"dev", "staging", "live"}

// Sources, the values of ops_update_cache.source. R57: no admin request writes the cache,
// so `manual` has no writer in M2.
const (
	SourceNotify = "notify"
	SourcePoll   = "poll"
)

const (
	// watchWait is how long one long poll is held. Patch caps it at 25 s.
	watchWait = 20 * time.Second
	// fetchGrace is on top of the wait: a fetch has this long to answer.
	fetchGrace = 10 * time.Second
	// minBackoff is the first delay after a failed watch fetch (R45).
	minBackoff = time.Second
	// driftGrace is how long the poll lets a watch that is already answering finish
	// before it calls a mismatch drift.
	driftGrace = 2 * time.Second
	// maxBody bounds a policy document. A block is at most a few KiB.
	maxBody = 1 << 20
)

// Fetch failure reasons, the label of ops_update_fetch_errors_total.
const (
	reasonUnreachable = "unreachable"
	reasonStatus      = "status"
	reasonBadBody     = "bad_json"
	reasonStore       = "store"
)

// Policy is one channel's document from GET /internal/patch/client/{channel} (R42).
type Policy struct {
	Channel          string          `json:"channel"`
	ReleaseID        int64           `json:"release_id"`
	ManifestETag     string          `json:"manifest_etag"`
	MinClientVersion string          `json:"min_client_version"`
	ClientUpdate     json.RawMessage `json:"client_update"`
}

// ErrNotModified is a held fetch whose wait ran out with nothing new.
var ErrNotModified = errors.New("reconcile: not modified")

// ErrNoRelease is a channel with nothing published yet. That is not a failure: an absent
// channel means no gate (decision G6).
var ErrNoRelease = errors.New("reconcile: channel has no release")

// FetchError is a failed fetch and the metric label for it. Its text never carries the key.
type FetchError struct {
	Reason string
	Err    error
}

func (e *FetchError) Error() string { return "reconcile: fetch: " + e.Err.Error() }
func (e *FetchError) Unwrap() error { return e.Err }

// Client reads Patch's internal listener with the patch_ops key.
type Client struct {
	BaseURL string
	Key     string
	HTTP    *http.Client
}

// Fetch reads channel's policy. With an etag and a wait, Patch holds the request until the
// policy differs from etag or the wait runs out. It returns the policy and its ETag.
func (c *Client) Fetch(ctx context.Context, channel, etag string, wait time.Duration) (Policy, string, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+fetchGrace)
	defer cancel()

	u := strings.TrimRight(c.BaseURL, "/") + "/internal/patch/client/" + url.PathEscape(channel)
	if wait > 0 {
		u += "?wait=" + strconv.Itoa(int(wait/time.Second))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Policy{}, "", &FetchError{reasonUnreachable, err}
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Policy{}, "", &FetchError{reasonUnreachable, err}
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		return Policy{}, etag, ErrNotModified
	case http.StatusNotFound:
		return Policy{}, "", ErrNoRelease
	default:
		return Policy{}, "", &FetchError{reasonStatus, fmt.Errorf("%s answered %d", channel, resp.StatusCode)}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return Policy{}, "", &FetchError{reasonUnreachable, err}
	}
	var p Policy
	if err := json.Unmarshal(raw, &p); err != nil {
		return Policy{}, "", &FetchError{reasonBadBody, fmt.Errorf("%s: %w", channel, err)}
	}
	// A body that does not say what it is must not replace a gate.
	if p.Channel != channel || p.ReleaseID < 1 || p.ManifestETag == "" || resp.Header.Get("ETag") == "" {
		return Policy{}, "", &FetchError{reasonBadBody, fmt.Errorf("%s: the document is incomplete", channel)}
	}
	return p, resp.Header.Get("ETag"), nil
}

// Store is the cache. *store.DB implements it.
type Store interface {
	ReadUpdateCache(ctx context.Context) ([]snapshot.ChannelRow, error)
	WriteUpdateCache(ctx context.Context, row snapshot.ChannelRow, source string) error
}

// Fetcher is the part of Client the reconciler uses.
type Fetcher interface {
	Fetch(ctx context.Context, channel, etag string, wait time.Duration) (Policy, string, error)
}

// Reconciler is the two loops and what they share. Build it with New.
type Reconciler struct {
	fetcher    Fetcher
	store      Store
	rebuilt    func(context.Context) error
	interval   time.Duration
	backoffMax time.Duration
	log        *slog.Logger
	now        func() time.Time
	wait       time.Duration // watchWait; tests shorten it
	grace      time.Duration // driftGrace; tests shorten it

	// Exclusive, when set, runs a term of reconciling only while this copy holds a lock
	// no other copy holds (*store.DB's TryExclusive under store.ReconcileLockKey),
	// reporting false when another copy holds it. The term lasts until ctx ends or the
	// lock is lost, which cancels the context it is given; a copy without the lock tries
	// again every interval, so a killed holder is replaced within one interval. Nil
	// reconciles for as long as Run runs, which is what one copy needs.
	Exclusive func(ctx context.Context, fn func(context.Context)) (bool, error)

	mu     sync.Mutex
	held   map[string]held
	lastOK map[string]time.Time

	drift     *prometheus.CounterVec
	errors    *prometheus.CounterVec
	releaseID *prometheus.GaugeVec
	age       *prometheus.GaugeVec
}

// held is what the cache says a channel is on. An id alone is not enough, because a
// rollback brings an earlier id back and two deployments can reuse one.
type held struct {
	ReleaseID    int64
	ManifestETag string
}

// New returns a Reconciler. rebuilt rebuilds the snapshot after a write, so a new policy
// is served at once rather than on the next timed rebuild.
func New(fetcher Fetcher, store Store, rebuilt func(context.Context) error, interval, backoffMax time.Duration, log *slog.Logger) *Reconciler {
	return &Reconciler{
		fetcher: fetcher, store: store, rebuilt: rebuilt, interval: interval, backoffMax: backoffMax, log: log,
		now: time.Now, wait: watchWait, grace: driftGrace,
		held: map[string]held{}, lastOK: map[string]time.Time{},
		drift: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ops_update_cache_drift_total",
			Help: "Update cache mismatches corrected by the poll: a release the watch did not deliver.",
		}, []string{"channel", "source"}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ops_update_fetch_errors_total",
			Help: "Failed reads of Patch's update policy, or writes of it to the cache. The last good policy stays.",
		}, []string{"channel", "reason"}),
		releaseID: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "ops_update_cache_release_id",
			Help: "The release each channel's cached update policy came from.",
		}, []string{"channel"}),
		age: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "ops_update_cache_age_seconds",
			Help: "Seconds since Patch last confirmed each channel's cached policy.",
		}, []string{"channel"}),
	}
}

// Collectors are the reconciler's metrics, for the server's registry.
func (r *Reconciler) Collectors() []prometheus.Collector {
	return []prometheus.Collector{r.drift, r.errors, r.releaseID, r.age}
}

// Run reconciles until ctx ends: for the whole run without Exclusive, and otherwise in
// terms, each while this copy holds the lock, trying to take it every interval.
func (r *Reconciler) Run(ctx context.Context) {
	if r.Exclusive == nil {
		r.term(ctx)
		return
	}
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		ran, err := r.Exclusive(ctx, r.term)
		switch {
		case err != nil && ctx.Err() == nil:
			r.log.Warn("cannot take the reconcile lock; trying again", slog.Any("error", err))
		case !ran && err == nil:
			r.log.Debug("another copy of ops holds the reconcile lock")
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// term seeds from the cache, compares once, then watches and polls until ctx ends. At the
// end it drops the per-channel gauges, so a copy that is not reconciling does not keep
// reporting a release or an age it no longer follows.
func (r *Reconciler) term(ctx context.Context) {
	defer r.endTerm()
	r.seed(ctx)
	// Not drift: nothing was watching while this process was down.
	r.poll(ctx, false)

	var wg sync.WaitGroup
	for _, ch := range Channels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.watch(ctx, ch)
		}()
	}

	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-t.C:
			r.poll(ctx, true)
		}
	}
}

func (r *Reconciler) endTerm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastOK = map[string]time.Time{}
	r.releaseID.Reset()
	r.age.Reset()
}

// seed reads what the cache already holds, so a restart, or a term after another copy's,
// compares against it instead of rewriting it. What this copy held before is forgotten:
// another copy may have written since. A failed read is not fatal: the write is
// conditional on the row differing.
func (r *Reconciler) seed(ctx context.Context) {
	r.mu.Lock()
	r.held = map[string]held{}
	r.mu.Unlock()
	rows, err := r.store.ReadUpdateCache(ctx)
	if err != nil {
		r.log.Warn("cannot read the update cache at start-up", slog.Any("error", err))
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, row := range rows {
		r.held[row.Channel] = held{row.ReleaseID, row.ManifestETag}
		r.releaseID.WithLabelValues(row.Channel).Set(float64(row.ReleaseID))
	}
}

// watch long-polls one channel until ctx ends, backing off after a failure (R45).
func (r *Reconciler) watch(ctx context.Context, channel string) {
	var etag string
	backoff := minBackoff
	for ctx.Err() == nil {
		p, tag, err := r.fetcher.Fetch(ctx, channel, etag, r.wait)
		switch {
		case err == nil:
			etag = tag
			backoff = minBackoff
			r.apply(ctx, p, SourceNotify)
		case errors.Is(err, ErrNotModified):
			backoff = minBackoff
			r.confirmed(channel)
		case errors.Is(err, ErrNoRelease):
			// Patch held the request for the whole wait, or this is a fake that did not.
			backoff = minBackoff
			if !sleep(ctx, minBackoff) {
				return
			}
		default:
			if ctx.Err() != nil {
				return
			}
			r.failed(channel, err)
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, r.backoffMax)
		}
	}
}

// poll compares every channel with Patch and corrects a mismatch. With countDrift, a
// mismatch that outlives driftGrace is one the watch missed.
func (r *Reconciler) poll(ctx context.Context, countDrift bool) {
	for _, ch := range Channels {
		if ctx.Err() != nil {
			return
		}
		p, _, err := r.fetcher.Fetch(ctx, ch, "", 0)
		switch {
		case errors.Is(err, ErrNoRelease):
			continue
		case err != nil:
			r.failed(ch, err)
			r.updateAge(ch)
			continue
		}
		if r.differs(p) && countDrift {
			// A watch that has just been woken is about to apply this very release.
			if !sleep(ctx, r.grace) {
				return
			}
			if r.differs(p) {
				r.drift.WithLabelValues(ch, SourcePoll).Inc()
				r.log.Warn("update cache drift corrected",
					slog.String("channel", ch), slog.Int64("release_id", p.ReleaseID))
			}
		}
		r.apply(ctx, p, SourcePoll)
	}
}

func (r *Reconciler) differs(p Policy) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held[p.Channel] != held{p.ReleaseID, p.ManifestETag}
}

// apply writes p when it differs from what is held. The lock covers the write, so the two
// loops cannot write one release twice or an older one over a newer.
func (r *Reconciler) apply(ctx context.Context, p Policy, source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := held{p.ReleaseID, p.ManifestETag}
	if r.held[p.Channel] == next {
		r.confirmedLocked(p.Channel)
		return
	}
	row := snapshot.ChannelRow{
		Channel: p.Channel, ReleaseID: p.ReleaseID, ManifestETag: p.ManifestETag,
		MinClientVersion: p.MinClientVersion, ClientUpdate: clientUpdate(p.ClientUpdate),
	}
	if err := r.store.WriteUpdateCache(ctx, row, source); err != nil {
		if ctx.Err() == nil {
			r.errors.WithLabelValues(p.Channel, reasonStore).Inc()
			r.log.Warn("cannot write the update cache; the last good policy stays",
				slog.String("channel", p.Channel), slog.Any("error", err))
		}
		return
	}
	r.held[p.Channel] = next
	r.releaseID.WithLabelValues(p.Channel).Set(float64(p.ReleaseID))
	r.confirmedLocked(p.Channel)
	r.log.Info("update policy cached", slog.String("channel", p.Channel),
		slog.Int64("release_id", p.ReleaseID), slog.String("source", source))
	if err := r.rebuilt(ctx); err != nil {
		// The timed rebuild picks it up within snapshot.RebuildInterval.
		r.log.Warn("snapshot rebuild after a cache write failed", slog.Any("error", err))
	}
}

// clientUpdate is the column value of a block: nil for JSON null, which is the column's
// own NULL (R5).
func clientUpdate(raw json.RawMessage) []byte {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return raw
}

func (r *Reconciler) confirmed(channel string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.confirmedLocked(channel)
}

func (r *Reconciler) confirmedLocked(channel string) {
	r.lastOK[channel] = r.now()
	r.age.WithLabelValues(channel).Set(0)
}

func (r *Reconciler) updateAge(channel string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if last, ok := r.lastOK[channel]; ok {
		r.age.WithLabelValues(channel).Set(r.now().Sub(last).Seconds())
	}
}

func (r *Reconciler) failed(channel string, err error) {
	reason := reasonUnreachable
	var fe *FetchError
	if errors.As(err, &fe) {
		reason = fe.Reason
	}
	r.errors.WithLabelValues(channel, reason).Inc()
	r.log.Warn("cannot read the update policy; the last good policy stays",
		slog.String("channel", channel), slog.String("reason", reason), slog.Any("error", err))
}

// sleep waits d, and reports false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
