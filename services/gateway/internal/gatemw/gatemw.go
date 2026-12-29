// Package gatemw is the ops gates at the edge (design/25-ops-gates.md): the
// middleware between auth and proxy. Rate limiting stays outside it, so a blocked client
// is still limited, and it runs after auth because it needs the staff flag. Gateway is the
// only place every player request passes, so this is where "blocked" is true rather than
// "blocked on the routes I remembered".
package gatemw

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"

	"gateway/gateway/internal/apierr"
	"gateway/gateway/internal/obslog"
	"gateway/gateway/internal/router"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"
)

// serviceLabel is this enforcer's value of the gate_* metrics' service label.
const serviceLabel = "gateway"

// Checker answers for one request. *enforcer.Enforcer implements it.
type Checker interface {
	Check(r *http.Request, class gatepolicy.Class, staff bool) enforcer.Outcome
}

// Wrap gates next by route's class. A class that is never gated is not wrapped at all,
// so a gateway with no snapshot still serves the manifest (R36). The class comes from the
// route table and nothing else (R28).
//
// auth.refresh is not wrapped either. Maintenance never blocks it, and the update check
// that R37 gives POST /auth/refresh runs in Auth, which holds the same snapshot. The class
// also covers logout and session revocation, which stay open to every build,
// and this table cannot tell those from a refresh without a client's word for it.
func Wrap(check Checker, route router.Route, next http.Handler) http.Handler {
	class := gatepolicy.Class(route.Class)
	if gatepolicy.NeverGated(class) || class == gatepolicy.ClassAuthRefresh {
		return next
	}
	staff := route.Group == router.GroupStaff
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := check.Check(r, class, staff)
		out.SetHeaders(w.Header())
		if out.Blocked {
			obslog.SetReason(r.Context(), out.Code)
			apierr.WriteErrorDetails(w, r, out.Status, out.Code, out.Message, out.Details)
			return
		}
		next.ServeHTTP(w, r)
	})
}

var (
	decisions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gate_decisions_total",
		Help: "What the gate policy said of a request, whatever GATE_ENFORCE_* turned on (R66).",
	}, []string{"service", "decision", "reason", "class"})
	clientOutdated = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gate_client_outdated_total",
		Help: "Requests from a client below the update gate, by service, platform and launcher.",
	}, []string{"service", "platform", "launcher"})
	platformUnmapped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gate_update_platform_unmapped_total",
		Help: "426 responses whose store action fell back to none because the platform has no store link.",
	}, []string{"platform"})
	snapshotMissing = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gate_snapshot_missing_total",
		Help: "Requests an unarmed enforcer let through because it has never held a snapshot.",
	}, []string{"service"})
	snapshotFetchErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gate_snapshot_fetch_errors_total",
		Help: "Failed snapshot fetches, by reason (network, status, bad_json, revision_regression).",
	}, []string{"service", "reason"})
	snapshotAge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gate_snapshot_age_seconds",
		Help: "Seconds since this enforcer last confirmed its snapshot with ops.",
	}, []string{"service"})
	clockOffset = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gate_clock_offset_seconds",
		Help: "Distance from this enforcer's clock to ops's at the last snapshot, before the clamp.",
	}, []string{"service"})
)

func init() {
	prometheus.MustRegister(decisions, clientOutdated, platformUnmapped, snapshotMissing,
		snapshotFetchErrors, snapshotAge, clockOffset)
	// Present from the first scrape, so an alert on an increase sees the first one.
	snapshotMissing.WithLabelValues(serviceLabel)
}

// Metrics reports an enforcer on the process's registry.
type Metrics struct{}

func (Metrics) Decision(decision, reason, class string) {
	decisions.WithLabelValues(serviceLabel, decision, reason, class).Inc()
}

// VersionCheck has no series here: R39's counters are Session's and Auth's.
func (Metrics) VersionCheck(string) {}

func (Metrics) ClientOutdated(platform, launcher string) {
	clientOutdated.WithLabelValues(serviceLabel, platform, launcher).Inc()
}

func (Metrics) PlatformUnmapped(platform string) { platformUnmapped.WithLabelValues(platform).Inc() }

func (Metrics) SnapshotMissing() { snapshotMissing.WithLabelValues(serviceLabel).Inc() }

func (Metrics) SnapshotFetchError(reason string) {
	snapshotFetchErrors.WithLabelValues(serviceLabel, reason).Inc()
}

func (Metrics) SnapshotAge(seconds float64) { snapshotAge.WithLabelValues(serviceLabel).Set(seconds) }

func (Metrics) ClockOffset(seconds float64) { clockOffset.WithLabelValues(serviceLabel).Set(seconds) }
