package server

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"
)

// Gate answers for one request. *enforcer.Enforcer implements it.
type Gate interface {
	Check(r *http.Request, class gatepolicy.Class, staff bool) enforcer.Outcome
}

// gate is the ops gates at Auth (design/25-ops-gates.md). It wraps
// POST /auth/anonymous and /auth/prototype, so a blocked build mints neither an account
// nor a token, and honours block_login; POST /auth/refresh, which maintenance never
// blocks but which runs the update check, because a refresh is a client request too; and
// DELETE /auth/account, which closes with the service.
//
// Auth enforces even though the gateway already did: a request that bypasses the gateway
// must still be refused, by the same evaluator, from the same snapshot, with the same
// body.
func (s *Server) gate(class gatepolicy.Class, next http.Handler) http.Handler {
	if s.deps.Gate == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := s.deps.Gate.Check(r, class, false)
		out.SetHeaders(w.Header())
		if out.Blocked {
			api.WriteErrorDetails(w, r, out.Status, out.Code, out.Message, out.Details)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// gateServiceLabel is this enforcer's value of the gate_* metrics' service label.
const gateServiceLabel = "auth"

// GateMetrics reports an enforcer on this service's registry (02-ops-gates §18). It is
// built before the enforcer and the server, because each needs it.
type GateMetrics struct {
	decisions           *prometheus.CounterVec
	clientVersionChecks *prometheus.CounterVec
	clientOutdated      *prometheus.CounterVec
	platformUnmapped    *prometheus.CounterVec
	snapshotMissing     *prometheus.CounterVec
	snapshotFetchErrors *prometheus.CounterVec
	snapshotAge         *prometheus.GaugeVec
	clockOffset         *prometheus.GaugeVec
}

// NewGateMetrics builds the collectors.
func NewGateMetrics() *GateMetrics {
	m := &GateMetrics{
		decisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gate_decisions_total",
			Help: "What the gate policy said of a request, whatever GATE_ENFORCE_* turned on (R66).",
		}, []string{"service", "decision", "reason", "class"}),
		clientVersionChecks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "auth_client_version_checks_total",
			Help: "X-Otomo-Client-Version checks at login and refresh, by result (current, outdated, missing, invalid, unchecked).",
		}, []string{"result"}),
		clientOutdated: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gate_client_outdated_total",
			Help: "Requests from a client below the update gate, by service, platform and launcher.",
		}, []string{"service", "platform", "launcher"}),
		platformUnmapped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gate_update_platform_unmapped_total",
			Help: "426 responses whose store action fell back to none because the platform has no store link.",
		}, []string{"platform"}),
		snapshotMissing: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gate_snapshot_missing_total",
			Help: "Requests an unarmed enforcer let through because it has never held a snapshot.",
		}, []string{"service"}),
		snapshotFetchErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gate_snapshot_fetch_errors_total",
			Help: "Failed snapshot fetches, by reason (network, status, bad_json, revision_regression).",
		}, []string{"service", "reason"}),
		snapshotAge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gate_snapshot_age_seconds",
			Help: "Seconds since this enforcer last confirmed its snapshot with ops.",
		}, []string{"service"}),
		clockOffset: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gate_clock_offset_seconds",
			Help: "Distance from this enforcer's clock to ops's at the last snapshot, before the clamp.",
		}, []string{"service"}),
	}
	// Present from the first scrape, so an alert on an increase sees the first one.
	m.snapshotMissing.WithLabelValues(gateServiceLabel)
	return m
}

// Collectors lists what to register.
func (m *GateMetrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.decisions, m.clientVersionChecks, m.clientOutdated, m.platformUnmapped,
		m.snapshotMissing, m.snapshotFetchErrors, m.snapshotAge, m.clockOffset}
}

// Decision implements enforcer.Metrics, as do the methods below.
func (m *GateMetrics) Decision(decision, reason, class string) {
	m.decisions.WithLabelValues(gateServiceLabel, decision, reason, class).Inc()
}
func (m *GateMetrics) VersionCheck(result string) {
	m.clientVersionChecks.WithLabelValues(result).Inc()
}
func (m *GateMetrics) ClientOutdated(platform, launcher string) {
	m.clientOutdated.WithLabelValues(gateServiceLabel, platform, launcher).Inc()
}
func (m *GateMetrics) PlatformUnmapped(platform string) {
	m.platformUnmapped.WithLabelValues(platform).Inc()
}
func (m *GateMetrics) SnapshotMissing() { m.snapshotMissing.WithLabelValues(gateServiceLabel).Inc() }
func (m *GateMetrics) SnapshotFetchError(reason string) {
	m.snapshotFetchErrors.WithLabelValues(gateServiceLabel, reason).Inc()
}
func (m *GateMetrics) SnapshotAge(seconds float64) {
	m.snapshotAge.WithLabelValues(gateServiceLabel).Set(seconds)
}
func (m *GateMetrics) ClockOffset(seconds float64) {
	m.clockOffset.WithLabelValues(gateServiceLabel).Set(seconds)
}
