// Cross-cutting middleware for the public listener: request IDs, structured access
// logging, request metrics and panic recovery. The wrapping order is set in
// publicHandler and is load-bearing; see the comment there.

package server

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// recordWriter wraps a ResponseWriter to remember the status the handler chose, which
// both the access log and the metrics counter need and neither can get after the
// fact. It must stay a drop-in for http.ResponseWriter: handlers that type-assert for
// Flusher or reach for http.ResponseController rely on the methods below.
type recordWriter struct {
	http.ResponseWriter
	status int
}

// WriteHeader records only the first call and forwards every call, matching
// net/http's own behaviour — a handler that calls it twice gets a superfluous-call
// warning from the server, and the recorded status must be the one actually sent.
func (w *recordWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write covers the handler that writes a body without ever calling WriteHeader, which
// net/http turns into an implicit 200.
func (w *recordWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flush forwards to the wrapped writer when it can flush, so streaming and SSE
// responses still reach the client as they are written instead of being buffered by
// the wrapper.
func (w *recordWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap exposes the wrapped writer to http.ResponseController, which follows this
// method to reach optional interfaces such as Flusher and Hijacker.
func (w *recordWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// routeLabel returns the route pattern rather than the raw path — "/auth/anonymous",
// not whatever the client sent. That keeps metrics cardinality bounded (an arbitrary
// path would mint a new time series per request) and keeps client-supplied path
// segments out of the logs. "unmatched" means the fallback handler served it.
func routeLabel(r *http.Request) string {
	if r.Pattern == "" {
		return "unmatched"
	}
	if i := strings.IndexByte(r.Pattern, ' '); i >= 0 {
		return r.Pattern[i+1:]
	}
	return r.Pattern
}

// withRequestID reuses an inbound X-Request-Id when it is a sane token, as Gateway's is,
// and mints a UUID otherwise, so a request from outside the mesh still gets an ID and
// a caller cannot choose what it says. The value is echoed back on the response and put
// in the context, which is how it reaches both the error envelope and every log line
// for the request.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if !saneRequestID(id) {
			id = uuid.New().String()
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(api.WithRequestID(r.Context(), id)))
	})
}

// saneRequestID accepts 8 to 64 characters of [A-Za-z0-9-], so a caller cannot put an
// arbitrary string into every log line and error body.
func saneRequestID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// withAccessLog writes one structured line per request, after the handler has
// returned so the status and duration are final. The raw path and query string are
// deliberately absent: they can carry player identifiers, and routeLabel's pattern is
// what dashboards group on anyway.
func (s *Server) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recordWriter{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		s.log.LogAttrs(r.Context(), slog.LevelInfo, "http_request",
			slog.String("method", r.Method),
			slog.String("route", routeLabel(r)),
			slog.Int("status", rec.status),
			slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000),
			slog.String("request_id", api.RequestID(r.Context())),
		)
	})
}

// withRecover turns a handler panic into a logged 500 in the COM-5 shape. The panic
// value and stack go to the log; the client is told only "internal server error", so
// an internal error message never leaks through a response body. Because it sits
// inside the log and metrics middleware, the failed request is still counted and
// still appears in the access log with its real 500.
func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			s.log.LogAttrs(r.Context(), slog.LevelError, "handler_panic",
				slog.Any("panic", v),
				slog.String("stack", string(debug.Stack())),
				slog.String("request_id", api.RequestID(r.Context())),
			)
			api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		}()
		next.ServeHTTP(w, r)
	})
}

// metrics holds the service's Prometheus instruments and the registry they are
// registered on.
type metrics struct {
	registry  *prometheus.Registry
	requests  *prometheus.CounterVec
	duration  *prometheus.HistogramVec
	jwksKeys  prometheus.Gauge
	buildInfo *prometheus.GaugeVec

	// AU-6: what each login and refresh ended in. Neither carries anything about the
	// caller: no device, account or token ever becomes a label.
	logins  *prometheus.CounterVec
	refresh *prometheus.CounterVec
	// The update gate (02-ops-gates §18, R64): checks by result, blocked clients by platform
	// and launcher (never by version), and store actions with no link (R12).
	// R27: account creation as a first-class counter, so the abuse alert does not
	// depend on a login outcome label.
	created *prometheus.CounterVec

	// design/21 §12: what external provider checks ended in, how long their outbound
	// calls took, and links and unlinks. New series, so no existing label set changes.
	providerChecks  *prometheus.CounterVec
	providerSeconds *prometheus.HistogramVec
	identityChanges *prometheus.CounterVec
}

// providerMethods are the external providers whose series exist from the first scrape.
var providerMethods = []string{identity.MethodSteam, identity.MethodGoogle, identity.MethodApple}

// registerProvider creates a provider's series so they exist from the first scrape. A
// generic provider's name is operator configuration, bounded by config.MaxOAuthProviders,
// so the label's cardinality is fixed at startup, never by a request.
func (m *metrics) registerProvider(method string) {
	for _, r := range identity.CheckResults {
		m.providerChecks.WithLabelValues(method, r)
	}
	m.providerSeconds.WithLabelValues(method)
	m.identityChanges.WithLabelValues(api.ActionLink, method, api.ChangeOK)
	m.identityChanges.WithLabelValues(api.ActionUnlink, method, api.ChangeOK)
}

// ProviderCheck counts one provider check (identity.Observer).
func (m *metrics) ProviderCheck(method, result string) {
	m.providerChecks.WithLabelValues(method, result).Inc()
}

// ProviderRequest times one outbound provider call (identity.Observer).
func (m *metrics) ProviderRequest(method string, d time.Duration) {
	m.providerSeconds.WithLabelValues(method).Observe(d.Seconds())
}

// IdentityChange counts one link or unlink (api.IdentityChanges).
func (m *metrics) IdentityChange(action, method, result string) {
	m.identityChanges.WithLabelValues(action, method, result).Inc()
}

// AccountCreated counts one created account (api.Outcomes).
func (m *metrics) AccountCreated(method string) {
	m.created.WithLabelValues(method).Inc()
}

// Login counts one POST /auth/anonymous (api.Outcomes).
func (m *metrics) Login(result string, newAccount bool) {
	m.logins.WithLabelValues(result, strconv.FormatBool(newAccount)).Inc()
}

// SetJWKSKeys updates auth_jwks_keys_active after the JWKS is rebuilt.
func (m *metrics) SetJWKSKeys(n int) {
	m.jwksKeys.Set(float64(n))
}

// Refresh counts one POST /auth/refresh (api.Outcomes).
func (m *metrics) Refresh(result string) {
	m.refresh.WithLabelValues(result).Inc()
}

// newMetrics builds a fresh registry rather than registering on the global default
// one, so two servers in a single test binary do not collide and neither inherits
// whatever else has been registered process-wide. version and jwksKeys are published
// as the auth_build_info and auth_jwks_keys_active gauges; the key count is updated
// again whenever serve rebuilds the JWKS (Server.SetJWKSKeyCount).
func newMetrics(version string, jwksKeys int, extra ...prometheus.Collector) *metrics {
	reg := prometheus.NewRegistry()

	m := &metrics{
		registry: reg,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_http_requests_total",
			Help: "HTTP requests handled, by route, method and status.",
		}, []string{"route", "method", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "auth_http_request_duration_seconds",
			Help:    "HTTP request latency in seconds, by route and method.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route", "method"}),
		jwksKeys: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "auth_jwks_keys_active",
			Help: "Signing keys currently published as active in the JWKS.",
		}),
		buildInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "auth_build_info",
			Help: "Build information; the sample value is always 1.",
		}, []string{"version"}),
		logins: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_logins_total",
			Help: "Device logins, by result (ok, invalid, quota, error) and whether the login created the account.",
		}, []string{"result", "new_account"}),
		created: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_accounts_created_total",
			Help: "Accounts created by a login, by method.",
		}, []string{"method"}),
		refresh: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_refresh_total",
			Help: "Refresh token exchanges, by result (ok, invalid, revoked, reuse_detected, raced, error).",
		}, []string{"result"}),
		providerChecks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_provider_checks_total",
			Help: "External provider credential checks (Steam, Google, Apple and each generic provider), by method and result (ok, invalid, replayed, banned, key_refused, unavailable, not_configured, rate_limited).",
		}, []string{"method", "result"}),
		providerSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "auth_provider_request_seconds",
			Help:    "Latency of the outbound call to an external provider, in seconds.",
			Buckets: []float64{.05, .1, .25, .5, 1, 2, 3, 5, 10},
		}, []string{"method"}),
		identityChanges: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_identity_changes_total",
			Help: "Links and unlinks of sign-in methods, by action, method and result.",
		}, []string{"action", "method", "result"}),
	}

	m.jwksKeys.Set(float64(jwksKeys))
	for _, method := range providerMethods {
		m.registerProvider(method)
	}
	m.buildInfo.WithLabelValues(version).Set(1)
	// Every series exists from the first scrape, so a rate() or an alert on
	// reuse_detected has a zero to start from rather than no data.
	for _, r := range []string{api.ResultOK, api.ResultInvalid, api.ResultError} {
		for _, n := range []string{"true", "false"} {
			m.logins.WithLabelValues(r, n)
		}
	}
	// A quota refusal never creates an account (R24).
	m.logins.WithLabelValues(api.ResultQuota, "false")
	m.created.WithLabelValues(store.MethodDevice)
	for _, r := range []string{api.ResultOK, api.ResultInvalid, api.ResultRevoked, api.ResultReuseDetected, api.ResultRaced, api.ResultError} {
		m.refresh.WithLabelValues(r)
	}

	reg.MustRegister(extra...)
	reg.MustRegister(
		collectors.NewGoCollector(),
		m.requests,
		m.duration,
		m.jwksKeys,
		m.buildInfo,
		m.logins,
		m.refresh,
		m.created,
		m.providerChecks,
		m.providerSeconds,
		m.identityChanges,
	)
	return m
}

// middleware records the request count and latency once the handler has returned, so
// a panicking request — which withRecover converts to a 500 rather than re-panicking
// — is still counted rather than vanishing from the metrics. It labels with
// routeLabel, the same value the access log uses, so logs and graphs can be read
// against each other.
func (m *metrics) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recordWriter{ResponseWriter: w}
		next.ServeHTTP(rec, r)

		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		route := routeLabel(r)
		m.requests.WithLabelValues(route, r.Method, strconv.Itoa(status)).Inc()
		m.duration.WithLabelValues(route, r.Method).Observe(time.Since(start).Seconds())
	})
}
