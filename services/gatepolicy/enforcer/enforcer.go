// Package enforcer is what Gateway, Auth and Session share around gatepolicy.Evaluate
// (design/25-ops-gates.md): it holds ops's snapshot, turns a
// request into a decision, applies GATE_ENFORCE_CLIENT_VERSION and
// GATE_ENFORCE_MAINTENANCE to it, and hands back the bodies and headers §11.1 fixes, so
// every enforcer answers with the same bytes.
//
// It fails open on availability and closed on content (§15). Before the first snapshot
// an enforcer is unarmed and gates nothing, because the gate is an availability control
// and failing closed would turn an ops deploy into a total outage. After it, a failed or
// unreadable fetch keeps the held snapshot, so an ops outage never lifts a gate.
package enforcer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
)

// Headers on an otherwise normal response inside a window (§11.1).
const (
	HeaderMaintenance = "X-Otomo-Maintenance"
	HeaderNoticeID    = "X-Otomo-Notice-Id"
	HeaderNoticeTitle = "X-Otomo-Notice-Title"
)

// HeaderInstance names the replica on a snapshot poll, so ops can show each replica's held
// revision apart. Informational: ops authenticates by key only.
const HeaderInstance = "X-Otomo-Instance"

// instanceID is the hostname (the container id under Docker), "" when unreadable.
var instanceID = sync.OnceValue(func() string {
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	return host
})

// LiveChannel is the update gate an enforcer reads: the channel players are on.
const LiveChannel = "live"

const (
	defaultRefresh   = 30 * time.Second
	defaultMaxAge    = 300 * time.Second
	defaultOffsetMax = 300 * time.Second
	// maxSnapshot bounds a snapshot read from ops; the body is a few KiB.
	maxSnapshot = 1 << 20
	// maxHeaderValue is R33's bound on a header value.
	maxHeaderValue = 200
)

// Reasons of gate_snapshot_fetch_errors_total (§15).
const (
	ReasonNetwork            = "network"
	ReasonStatus             = "status"
	ReasonBadJSON            = "bad_json"
	ReasonRevisionRegression = "revision_regression"
)

// MaintenanceMode is GATE_ENFORCE_MAINTENANCE (§17).
type MaintenanceMode string

const (
	MaintenanceOff     MaintenanceMode = "off"
	MaintenanceEnforce MaintenanceMode = "enforce"
)

// ParseMaintenanceMode reads a mode; "" is off.
func ParseMaintenanceMode(raw string) (MaintenanceMode, error) {
	switch m := MaintenanceMode(strings.ToLower(strings.TrimSpace(raw))); m {
	case "", MaintenanceOff:
		return MaintenanceOff, nil
	case MaintenanceEnforce:
		return m, nil
	}
	return "", fmt.Errorf("%q is not off or enforce", raw)
}

// Settings are the GATE_* keys of §17.
type Settings struct {
	SnapshotURL    string          // GATE_SNAPSHOT_URL
	KeyPath        string          // GATE_SERVICE_KEY_PATH
	Refresh        time.Duration   // GATE_SNAPSHOT_REFRESH
	MaxAge         time.Duration   // GATE_SNAPSHOT_MAX_AGE
	ClockOffsetMax time.Duration   // GATE_CLOCK_OFFSET_MAX
	ClientVersion  clientgate.Mode // GATE_ENFORCE_CLIENT_VERSION
	Maintenance    MaintenanceMode // GATE_ENFORCE_MAINTENANCE
}

// SettingsFromEnv reads the GATE_* keys through getenv, and returns each problem it
// finds. A deployment that turns enforcement on with nowhere to read the snapshot from
// is refused here, rather than starting unarmed and looking enforced.
func SettingsFromEnv(getenv func(string) string) (Settings, []string) {
	var problems []string
	s := Settings{SnapshotURL: strings.TrimSpace(getenv("GATE_SNAPSHOT_URL")), KeyPath: strings.TrimSpace(getenv("GATE_SERVICE_KEY_PATH"))}
	duration := func(key string, def time.Duration) time.Duration {
		raw := strings.TrimSpace(getenv(key))
		if raw == "" {
			return def
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			problems = append(problems, fmt.Sprintf("%s %q is not a positive duration", key, raw))
			return def
		}
		return d
	}
	s.Refresh = duration("GATE_SNAPSHOT_REFRESH", defaultRefresh)
	s.MaxAge = duration("GATE_SNAPSHOT_MAX_AGE", defaultMaxAge)
	s.ClockOffsetMax = duration("GATE_CLOCK_OFFSET_MAX", defaultOffsetMax)

	var err error
	if s.ClientVersion, err = clientgate.ParseMode(getenv("GATE_ENFORCE_CLIENT_VERSION")); err != nil {
		problems = append(problems, "GATE_ENFORCE_CLIENT_VERSION "+err.Error())
	}
	if s.Maintenance, err = ParseMaintenanceMode(getenv("GATE_ENFORCE_MAINTENANCE")); err != nil {
		problems = append(problems, "GATE_ENFORCE_MAINTENANCE "+err.Error())
	}
	if s.SnapshotURL != "" {
		if u, err := url.Parse(s.SnapshotURL); err != nil || u.Host == "" {
			problems = append(problems, fmt.Sprintf("GATE_SNAPSHOT_URL %q is not an absolute URL", s.SnapshotURL))
		}
		if s.KeyPath == "" {
			problems = append(problems, "GATE_SERVICE_KEY_PATH is required with GATE_SNAPSHOT_URL")
		}
	} else if s.ClientVersion == clientgate.ModeWarn || s.ClientVersion == clientgate.ModeEnforce || s.Maintenance == MaintenanceEnforce {
		problems = append(problems, "GATE_SNAPSHOT_URL is required when a GATE_ENFORCE_* key is on")
	}
	return s, problems
}

// Metrics is where an enforcer reports. Each service implements it on its own registry,
// which keeps this module free of a Prometheus dependency (R29).
type Metrics interface {
	Decision(decision, reason, class string)  // gate_decisions_total
	VersionCheck(result string)               // <service>_client_version_checks_total
	ClientOutdated(platform, launcher string) // gate_client_outdated_total
	PlatformUnmapped(platform string)         // gate_update_platform_unmapped_total
	SnapshotMissing()                         // gate_snapshot_missing_total
	SnapshotFetchError(reason string)         // gate_snapshot_fetch_errors_total
	SnapshotAge(seconds float64)              // gate_snapshot_age_seconds
	ClockOffset(seconds float64)              // gate_clock_offset_seconds
}

// Deps is what New needs beyond Settings.
type Deps struct {
	Metrics Metrics
	Logger  *slog.Logger
	// RequestID reads the request ID from a request's context, for the log line a warn
	// mode writes. Nil logs none.
	RequestID func(context.Context) string
	Client    *http.Client     // nil uses a 5 s client
	Now       func() time.Time // nil means time.Now
}

// held is one snapshot and what was learned when it arrived.
type held struct {
	snapshot gatepolicy.Snapshot
	etag     string
	offset   time.Duration
	fetched  time.Time
}

// Enforcer holds a snapshot and answers for requests. The zero Settings give an unarmed
// enforcer that never fetches.
type Enforcer struct {
	settings Settings
	key      string
	deps     Deps

	current atomic.Pointer[held]
	mu      sync.Mutex // serialises fetches
	stale   atomic.Bool
}

// New builds an enforcer, reading its service key. A key that cannot be read stops the
// process at start-up rather than leaving it unarmed without a word.
func New(s Settings, deps Deps) (*Enforcer, error) {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Client == nil {
		deps.Client = &http.Client{Timeout: 5 * time.Second}
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.Metrics == nil {
		deps.Metrics = nopMetrics{}
	}
	if s.Refresh <= 0 {
		s.Refresh = defaultRefresh
	}
	if s.MaxAge <= 0 {
		s.MaxAge = defaultMaxAge
	}
	if s.ClockOffsetMax <= 0 {
		s.ClockOffsetMax = defaultOffsetMax
	}
	if s.ClientVersion == "" {
		s.ClientVersion = clientgate.ModeOff
	}
	if s.Maintenance == "" {
		s.Maintenance = MaintenanceOff
	}
	e := &Enforcer{settings: s, deps: deps}
	if s.SnapshotURL != "" {
		raw, err := os.ReadFile(s.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("gate service key: %w", err)
		}
		e.key = strings.TrimSpace(string(raw))
		if e.key == "" {
			return nil, fmt.Errorf("gate service key %s is empty", s.KeyPath)
		}
	}
	return e, nil
}

// Set replaces the held snapshot. It is for tests.
func (e *Enforcer) Set(s gatepolicy.Snapshot) {
	e.current.Store(&held{snapshot: s, etag: etagFor(s.Revision), fetched: e.deps.Now()})
}

// Revision returns the held snapshot's revision, 0 when unarmed.
func (e *Enforcer) Revision() int64 {
	if h := e.current.Load(); h != nil {
		return h.snapshot.Revision
	}
	return 0
}

// Run fetches at once and then every Refresh until ctx ends (R46). A conditional GET at
// that cadence is both the "at most every 30 s" and the "at least every 5 minutes" of
// R46: an unchanged snapshot is a 304, and a stalled connection is seen within one tick.
func (e *Enforcer) Run(ctx context.Context) {
	if e.settings.SnapshotURL == "" {
		return
	}
	t := time.NewTicker(e.settings.Refresh)
	defer t.Stop()
	for {
		if err := e.Fetch(ctx); err != nil && ctx.Err() == nil {
			e.deps.Logger.Warn("gate snapshot fetch failed; keeping what is held", slog.Any("error", err))
		}
		e.reportAge()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (e *Enforcer) reportAge() {
	h := e.current.Load()
	if h == nil {
		return
	}
	age := e.deps.Now().Sub(h.fetched)
	e.deps.Metrics.SnapshotAge(age.Seconds())
	switch over := age > e.settings.MaxAge; {
	case over && !e.stale.Swap(true):
		// Still used: a window lives in the snapshot, not in its age (§15).
		e.deps.Logger.Warn("gate snapshot is older than GATE_SNAPSHOT_MAX_AGE; still enforcing it",
			slog.Int64("revision", h.snapshot.Revision))
	case !over:
		e.stale.Store(false)
	}
}

// errFetch carries the reason a fetch failed, for the metric.
type errFetch struct {
	reason string
	err    error
}

func (e errFetch) Error() string { return e.err.Error() }
func (e errFetch) Unwrap() error { return e.err }

// Fetch polls once. A 304 keeps the snapshot and proves ops reachable; a 200 replaces it
// only when the body parses and its revision does not go backwards (R6); anything else
// is an error and changes nothing.
func (e *Enforcer) Fetch(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	err := e.fetch(ctx)
	var f errFetch
	if errors.As(err, &f) {
		e.deps.Metrics.SnapshotFetchError(f.reason)
	}
	return err
}

func (e *Enforcer) fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.settings.SnapshotURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	if id := instanceID(); id != "" {
		req.Header.Set(HeaderInstance, id)
	}
	h := e.current.Load()
	if h != nil {
		req.Header.Set("If-None-Match", h.etag)
	}
	resp, err := e.deps.Client.Do(req)
	if err != nil {
		return errFetch{ReasonNetwork, err}
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNotModified:
		if h != nil {
			next := *h
			next.fetched = e.deps.Now()
			e.current.Store(&next)
		}
		return nil
	case http.StatusOK:
	default:
		return errFetch{ReasonStatus, fmt.Errorf("gate snapshot: status %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshot+1))
	if err != nil {
		return errFetch{ReasonNetwork, err}
	}
	if len(body) > maxSnapshot {
		return errFetch{ReasonBadJSON, fmt.Errorf("gate snapshot is larger than %d bytes", maxSnapshot)}
	}
	s, err := gatepolicy.ParseSnapshot(body)
	if err != nil {
		return errFetch{ReasonBadJSON, err}
	}
	if h != nil && s.Revision < h.snapshot.Revision {
		return errFetch{ReasonRevisionRegression,
			fmt.Errorf("gate snapshot revision %d is below the held %d", s.Revision, h.snapshot.Revision)}
	}
	now := e.deps.Now()
	etag := resp.Header.Get("ETag")
	if etag == "" {
		etag = etagFor(s.Revision)
	}
	e.current.Store(&held{snapshot: s, etag: etag, offset: e.clockOffset(s.ServerTime, now), fetched: now})
	return nil
}

func etagFor(revision int64) string { return `"` + strconv.FormatInt(revision, 10) + `"` }

// clockOffset is R8: the distance to ops's clock, applied to schedule arithmetic so a
// skewed enforcer agrees about a window boundary, and clamped so a wrong ops clock cannot
// move a window by hours. The gauge reports the true distance.
func (e *Enforcer) clockOffset(serverTime, now time.Time) time.Duration {
	offset := serverTime.Sub(now)
	e.deps.Metrics.ClockOffset(offset.Seconds())
	limit := e.settings.ClockOffsetMax
	switch {
	case offset > limit:
		return limit
	case offset < -limit:
		return -limit
	}
	return offset
}

// Outcome is what a service does with a request. With Blocked false it goes on, carrying
// Headers. With Blocked true the service answers Status with the COM-5 error Code, Message
// and Details, and the request stops there.
type Outcome struct {
	Blocked bool
	Status  int
	Code    string
	Message string
	Details any
	Headers [][2]string
}

// SetHeaders writes the outcome's headers.
func (o Outcome) SetHeaders(h http.Header) {
	for _, kv := range o.Headers {
		h.Set(kv[0], kv[1])
	}
}

// Check answers for one request of class.
//
// What the policy says is always counted in gate_decisions_total, whatever the modes:
// that is how phase 2 learns what the gate would block before it blocks anyone (R66). The
// response changes only for what a mode turns on, so with both keys off every request
// passes untouched (R69). With GATE_ENFORCE_CLIENT_VERSION=warn the 426 that would be
// sent is counted and logged and the request passes (R60).
func (e *Enforcer) Check(r *http.Request, class gatepolicy.Class, staff bool) Outcome {
	if gatepolicy.NeverGated(class) { // before the snapshot is consulted (R36)
		return Outcome{}
	}
	h := e.current.Load()
	if h == nil {
		if e.settings.SnapshotURL != "" {
			e.deps.Metrics.SnapshotMissing()
		}
		if e.settings.ClientVersion != clientgate.ModeOff {
			e.deps.Metrics.VersionCheck(clientgate.ResultUnchecked)
		}
		return Outcome{}
	}

	facts := gatepolicy.Facts{Class: class, Staff: staff, Channel: LiveChannel, Now: e.deps.Now().Add(h.offset),
		Platform: r.Header.Get(clientgate.HeaderPlatform), Launcher: r.Header.Get(clientgate.HeaderLauncher),
		ClientVersion: strings.TrimSpace(r.Header.Get(clientgate.HeaderVersion)), Locale: r.Header.Get("Accept-Language")}
	full := gatepolicy.Evaluate(h.snapshot, facts)
	e.deps.Metrics.Decision(string(full.Kind), reasonLabel(full.Reason), string(class))

	versionOn := e.settings.ClientVersion != clientgate.ModeOff
	maintenanceOn := e.settings.Maintenance != MaintenanceOff
	if !versionOn && !maintenanceOn {
		return Outcome{}
	}
	if versionOn {
		e.deps.Metrics.VersionCheck(full.Check)
	}

	// The snapshot with the gates a mode has switched off taken out of it.
	s := h.snapshot
	if !versionOn {
		s.Update = gatepolicy.Update{}
	}
	if !maintenanceOn {
		s.Maintenance = gatepolicy.Maintenance{Mode: gatepolicy.ModeOff}
	}
	d := gatepolicy.Evaluate(s, facts)

	if d.Outdated != nil {
		launcher := clientgate.NormaliseLauncher(facts.Launcher)
		e.deps.Metrics.ClientOutdated(d.Platform, launcher)
		if d.Outdated.Unmapped {
			e.deps.Metrics.PlatformUnmapped(d.Platform)
		}
		if d.Reason == gatepolicy.ReasonClientOutdated && e.settings.ClientVersion == clientgate.ModeWarn {
			e.logWarned(r, d)
			// It passes, so a window's notice still reaches it (R32 bars one on a 426 only).
			s.Update = gatepolicy.Update{}
			d = gatepolicy.Evaluate(s, facts)
		}
	}

	switch d.Kind {
	case gatepolicy.Block:
		if d.Reason == gatepolicy.ReasonClientOutdated {
			return Outcome{Blocked: true, Status: http.StatusUpgradeRequired, Code: clientgate.Code,
				Message: d.Outdated.Message, Details: d.Outdated.Details}
		}
		body := gatepolicy.Blocked(s.Maintenance, s.Revision, facts.Locale)
		return Outcome{Blocked: true, Status: http.StatusServiceUnavailable, Code: body.Error.Code,
			Message: body.Error.Message, Details: body.Error.Details,
			Headers: [][2]string{{"Retry-After", strconv.Itoa(d.RetryAfter)}}}
	case gatepolicy.Warn:
		return Outcome{Headers: warningHeaders(d.Notice)}
	}
	return Outcome{}
}

func (e *Enforcer) logWarned(r *http.Request, d gatepolicy.Decision) {
	var requestID string
	if e.deps.RequestID != nil {
		requestID = e.deps.RequestID(r.Context())
	}
	// The version goes in the log line, never in a metric label (R64).
	e.deps.Logger.LogAttrs(r.Context(), slog.LevelInfo, "client_outdated (warn, let through)",
		slog.String("reason", d.Outdated.Details.Reason), slog.String("platform", d.Platform),
		slog.String("have", d.Have), slog.String("minimum", d.Need),
		slog.String("request_id", requestID))
}

// reasonLabel is the metric's reason, which has a value for "no reason".
func reasonLabel(r gatepolicy.Reason) string {
	if r == "" {
		return "none"
	}
	return string(r)
}

// warningHeaders is §11.1's three headers. Exempt classes get them too (R24).
func warningHeaders(n *gatepolicy.Notice) [][2]string {
	headers := [][2]string{{HeaderMaintenance, gatepolicy.ModeWarning}}
	if n == nil {
		return headers
	}
	if v := headerValue(n.ID); v != "" {
		headers = append(headers, [2]string{HeaderNoticeID, v})
	}
	title := n.Title["default"]
	if title == "" {
		title = firstValue(n.Title)
	}
	if v := headerValue(title); v != "" {
		headers = append(headers, [2]string{HeaderNoticeTitle, v})
	}
	return headers
}

// firstValue is the value of the first key in order, so a title with no default locale
// still gives one answer on every enforcer.
func firstValue(m map[string]string) string {
	first := ""
	for k := range m {
		if first == "" || k < first {
			first = k
		}
	}
	return m[first]
}

// headerValue keeps a value to R33's terms: printable ASCII, at most 200 characters.
// Localised text lives in the notice payload, not in a header.
func headerValue(s string) string {
	var b strings.Builder
	for _, c := range s {
		if b.Len() == maxHeaderValue {
			break
		}
		if c >= 0x20 && c < 0x7f {
			b.WriteRune(c)
		}
	}
	return strings.TrimSpace(b.String())
}

type nopMetrics struct{}

func (nopMetrics) Decision(string, string, string) {}
func (nopMetrics) VersionCheck(string)             {}
func (nopMetrics) ClientOutdated(string, string)   {}
func (nopMetrics) PlatformUnmapped(string)         {}
func (nopMetrics) SnapshotMissing()                {}
func (nopMetrics) SnapshotFetchError(string)       {}
func (nopMetrics) SnapshotAge(float64)             {}
func (nopMetrics) ClockOffset(float64)             {}
