package formation

import "github.com/prometheus/client_golang/prometheus"

// Outcomes is every value the result label takes, in a stable order. Every one is
// initialised to 0 at start, so a series exists before the first event and an alert can
// tell "no attempts" from "the metric is missing".
var Outcomes = []string{
	OutcomeFormed,
	OutcomeNotEnough,
	OutcomeClaimLost,
	OutcomePlacementFailed,
	OutcomeError,
	OutcomeTimedOut,
	OutcomeNoRules,
	OutcomeLaneBusy,
}

// Metrics is formation's counter. It is one number per outcome rather than a gauge of
// queue depth, because the question an operator asks of this worker is "did it form, and
// if not why" — the depth belongs to the queue and arrives with design/19 MM-7.
type Metrics struct {
	attempts *prometheus.CounterVec
}

// NewMetrics returns the counters, registered by the server from Collector.
func NewMetrics() *Metrics {
	m := &Metrics{
		attempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "matchmaker_formation_attempts_total",
			Help: "Formation attempts by outcome (formed, not_enough, claim_lost, placement_failed, error, timed_out, no_rules, lane_busy).",
		}, []string{"result"}),
	}
	for _, outcome := range Outcomes {
		m.attempts.WithLabelValues(outcome).Add(0)
	}
	return m
}

// Observe counts one attempt outcome.
func (m *Metrics) Observe(outcome string) {
	if m == nil || m.attempts == nil {
		return
	}
	m.attempts.WithLabelValues(outcome).Inc()
}

// Collector is what the server registers.
func (m *Metrics) Collector() prometheus.Collector { return m.attempts }
