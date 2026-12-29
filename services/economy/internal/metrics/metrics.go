// Package metrics owns the economy service's Prometheus collectors: the HTTP counter the
// server wires in, and the four the ledger maintains (EC-B2).
//
// No label carries a player id, a key, a match id or a request id. The label values here are
// closed sets — an operation name, a result, a configured currency code — so a busy service
// cannot grow its series by being called.
package metrics

import (
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Ledger holds the ledger's own collectors and implements store.Recorder.
type Ledger struct {
	entries           *prometheus.CounterVec
	grants            *prometheus.CounterVec
	insufficient      *prometheus.CounterVec
	triggers          *prometheus.CounterVec
	autoClaims        *prometheus.CounterVec
	imbalance         prometheus.Gauge
	reconcileRuns     *prometheus.CounterVec
	reconcileLastRun  prometheus.Gauge
	reconcileLastOK   prometheus.Gauge
	reconcileDuration prometheus.Gauge
	reconcileChecked  prometheus.Gauge
	reconcileInterval prometheus.Gauge
	configLoads       *prometheus.CounterVec
	hookRuns          *prometheus.CounterVec
	hookLatency       *prometheus.HistogramVec
	release           prometheus.Gauge
	trustViolations   *prometheus.CounterVec
	matchReports      *prometheus.CounterVec
	instanceOps       *prometheus.CounterVec
}

// New builds the collectors. They are registered by the server beside its own.
func New() *Ledger {
	l := &Ledger{
		entries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_ledger_entries_total",
			Help: "Ledger entries appended, by the operation that wrote them.",
		}, []string{"op"}),
		grants: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_grants_total",
			Help: "Calls into the grant path, by result: applied, replayed or refused.",
		}, []string{"result"}),
		insufficient: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_insufficient_total",
			Help: "Debits refused because the balance was too low, by currency.",
		}, []string{"currency"}),
		triggers: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_entitlement_triggers_total",
			Help: "Entitlement trigger outcomes per fact report, by result (minted, skipped, refused) and code (the refusal's code or the skip's reason).",
		}, []string{"result", "code"}),
		autoClaims: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_auto_claims_total",
			Help: "Steps of auto_claim tracks, by result (claimed, refused) and code (the refusal's reason; empty when claimed).",
		}, []string{"result", "code"}),
		imbalance: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "economy_ledger_imbalance",
			Help: "Accounts whose cached balance disagreed with the sum of their entries at the last reconciliation.",
		}),
		reconcileRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_reconcile_runs_total",
			Help: "Reconciliation passes, by result: ok (no drift), drift (at least one account disagreed) or failed (the pass itself could not complete).",
		}, []string{"result"}),
		reconcileLastRun: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "economy_reconcile_last_run_timestamp_seconds",
			Help: "Unix time the last reconciliation pass finished, whether it succeeded or failed; 0 before the first.",
		}),
		reconcileLastOK: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "economy_reconcile_last_success_timestamp_seconds",
			Help: "Unix time the last reconciliation pass completed (with or without drift); 0 before the first.",
		}),
		reconcileDuration: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "economy_reconcile_duration_seconds",
			Help: "How long the last reconciliation pass took.",
		}),
		reconcileChecked: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "economy_reconcile_accounts_checked",
			Help: "Accounts the last successful reconciliation pass compared.",
		}),
		reconcileInterval: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "economy_reconcile_interval_seconds",
			Help: "The configured gap between reconciliation passes, so a staleness alert can be a multiple of it.",
		}),
		configLoads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_config_loads_total",
			Help: "Attempts to load the rule documents, by result: applied, unchanged or failed.",
		}, []string{"result"}),
		release: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "economy_config_release",
			Help: "The config release id the rules in force came from; 0 when they came from the environment.",
		}),
		trustViolations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_trust_violations_total",
			Help: "Limits of the economy.trust document that a payout met, by route (grants, loot, match_report), check (grant_route, budget_item, budget_currency, budget_matches, class_unlisted, class_count, max_classes, unit_cap, match_not_observed) and mode: observe (counted, the call went on: a would-be refusal) or enforce (applied).",
		}, []string{"route", "check", "mode"}),
		matchReports: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_match_reports_total",
			Help: "Per-player match reports, by result: applied, replayed or refused.",
		}, []string{"tier", "result"}),
		instanceOps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_instance_ops_total",
			Help: "Operations on copies of instanced items, by op (grant: one per copy rolled, or per grant or roll refused at the copy limit; upgrade; dismantle) and result: applied, replayed or refused.",
		}, []string{"op", "result"}),
		hookRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "economy_hook_runs_total",
			Help: "Hook runs (design/44), by hook, point, status (ok, reused, error, timeout, disabled, no_secret, audit_failed) and what was applied (allow, deny, modify).",
		}, []string{"hook", "point", "status", "applied"}),
		hookLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "economy_hook_duration_seconds",
			Help:    "Time from a hook request to its answer or failure, by hook.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2},
		}, []string{"hook"}),
	}
	for _, r := range []string{"applied", "replayed", "refused"} {
		l.matchReports.WithLabelValues("dedicated", r)
	}
	for _, op := range []string{"upgrade", "dismantle"} {
		for _, r := range []string{"applied", "replayed", "refused"} {
			l.instanceOps.WithLabelValues(op, r)
		}
	}
	for _, r := range []string{"applied", "refused"} {
		l.instanceOps.WithLabelValues("grant", r)
	}
	// The three results exist at zero before the first attempt, so an alert on "no successful
	// load for an hour" reads a real series rather than a missing one.
	for _, r := range []string{"applied", "unchanged", "failed"} {
		l.configLoads.WithLabelValues(r)
	}
	// Likewise the three reconciliation results, so a failure alert reads a real series.
	for _, r := range []string{"ok", "drift", "failed"} {
		l.reconcileRuns.WithLabelValues(r)
	}
	return l
}

// EntryAppended counts one appended entry.
func (m *Ledger) EntryAppended(op string) { m.entries.WithLabelValues(op).Inc() }

// Grant counts one call into the grant path and how it ended.
func (m *Ledger) Grant(result string) { m.grants.WithLabelValues(result).Inc() }

// Insufficient counts one refused debit.
func (m *Ledger) Insufficient(currency string) { m.insufficient.WithLabelValues(currency).Inc() }

// EntitlementTrigger counts one trigger outcome.
func (m *Ledger) EntitlementTrigger(result, code string) {
	m.triggers.WithLabelValues(result, code).Inc()
}

// Instance counts one operation on a copy of an instanced item.
func (m *Ledger) Instance(op, result string) { m.instanceOps.WithLabelValues(op, result).Inc() }

// AutoClaim counts one auto-claimed step.
func (m *Ledger) AutoClaim(result, code string) {
	m.autoClaims.WithLabelValues(result, code).Inc()
}

// Imbalance records how many accounts disagreed at the last reconciliation. Zero is the
// healthy value and is set explicitly, so "no series" is never mistaken for "not checked".
func (m *Ledger) Imbalance(accounts int) { m.imbalance.Set(float64(accounts)) }

// Collectors returns the collectors for registration.
func (m *Ledger) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.entries, m.grants, m.insufficient, m.triggers, m.autoClaims, m.imbalance,
		m.reconcileRuns, m.reconcileLastRun, m.reconcileLastOK, m.reconcileDuration, m.reconcileChecked, m.reconcileInterval,
		m.configLoads, m.release, m.trustViolations, m.matchReports, m.instanceOps, m.hookRuns, m.hookLatency}
}

// HookRun counts one hook run and observes its latency (hooks.Recorder).
func (m *Ledger) HookRun(hook, point, status, applied string, latency time.Duration) {
	m.hookRuns.WithLabelValues(hook, point, status, applied).Inc()
	if status != "audit_failed" && status != "disabled" && status != "reused" {
		m.hookLatency.WithLabelValues(hook).Observe(latency.Seconds())
	}
}

// ConfigLoad counts one attempt to load the rule documents by result.
func (m *Ledger) ConfigLoad(result string) { m.configLoads.WithLabelValues(result).Inc() }

// ConfigRelease records which config release the rules in force came from. A release id is
// numeric and only ever moves forward, so a gauge is the right shape: an operator reading a
// deployment can see at a glance whether the service is following the channel.
func (m *Ledger) ConfigRelease(release string) {
	var id int64
	_, _ = fmt.Sscanf(release, "%d", &id)
	m.release.Set(float64(id))
}

// ReconcileInterval publishes the configured gap between passes.
func (m *Ledger) ReconcileInterval(d time.Duration) { m.reconcileInterval.Set(d.Seconds()) }

// ReconcileDone records a pass that completed: how many accounts it compared and how many of them
// disagreed. Drift is published through the same gauge the alert reads, so one call keeps the
// gauge, the counter and the timestamps consistent.
func (m *Ledger) ReconcileDone(now time.Time, took time.Duration, checked, drift int) {
	result := "ok"
	if drift > 0 {
		result = "drift"
	}
	m.reconcileRuns.WithLabelValues(result).Inc()
	m.imbalance.Set(float64(drift))
	m.reconcileChecked.Set(float64(checked))
	m.reconcileDuration.Set(took.Seconds())
	m.reconcileLastRun.Set(float64(now.Unix()))
	m.reconcileLastOK.Set(float64(now.Unix()))
}

// ReconcileFailed records a pass that could not complete. The imbalance gauge is left alone: a
// failed pass learned nothing, so it must neither clear a standing drift nor invent one.
func (m *Ledger) ReconcileFailed(now time.Time, took time.Duration) {
	m.reconcileRuns.WithLabelValues("failed").Inc()
	m.reconcileDuration.Set(took.Seconds())
	m.reconcileLastRun.Set(float64(now.Unix()))
}

// TrustViolation counts one limit of economy.trust that a payout met. In mode observe it is a
// would-be refusal: the call went on. No label carries a player, a match or a class.
func (m *Ledger) TrustViolation(route, check, mode string) {
	m.trustViolations.WithLabelValues(route, check, mode).Inc()
}

// MatchReport counts one player's match report by result.
func (m *Ledger) MatchReport(result string) {
	m.matchReports.WithLabelValues("dedicated", result).Inc()
}
