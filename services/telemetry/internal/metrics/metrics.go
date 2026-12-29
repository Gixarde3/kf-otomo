// Package metrics holds the telemetry service's Prometheus collectors.
//
// Every label has a closed, small set of values, written here or in the caller's constants: a result,
// a reason, an event kind, a retention table. Nothing a client sends (an event name, a version, a
// player) ever becomes a label, so a hostile client cannot grow the series count.
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/telemetry/internal/store"
)

// Metrics is the service's collector set.
type Metrics struct {
	Batches      *prometheus.CounterVec // result: accepted, rejected, limited, unavailable
	Events       *prometheus.CounterVec // kind: session_start, session_end, event; result: accepted, dropped
	Dropped      *prometheus.CounterVec // reason: the ingest.Drop* set
	Crashes      *prometheus.CounterVec // result: stored, rejected, limited, unavailable
	CrashKinds   *prometheus.CounterVec // kind: exception, crash, error (stored reports only)
	NewGroups    prometheus.Counter
	Regressions  prometheus.Counter
	LogsDropped  *prometheus.CounterVec // reason: full, error, group_cap
	LogsEvicted  prometheus.Counter
	Busy         *prometheus.CounterVec // kind: batch, crash_player, crash
	Limited      *prometheus.CounterVec // scope: batch, crash; reason: rate, quota
	SweepSteps   *prometheus.CounterVec // step, result
	SweepDeleted *prometheus.CounterVec // table: a fixed set
	SweepLast    prometheus.Gauge       // unix seconds of the last pass

	LogBytes         prometheus.Gauge
	LogBytesMax      prometheus.Gauge
	GroupsOpen       prometheus.Gauge
	GroupsRegressed  prometheus.Gauge
	Sessions30d      prometheus.Gauge
	CrashEventsTotal prometheus.Gauge
}

// New builds the collectors and sets the constant ones.
func New(logBytesMax int64) *Metrics {
	m := &Metrics{
		Batches: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_batches_total",
			Help: "Telemetry batches received, by outcome."}, []string{"result"}),
		Events: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_events_total",
			Help: "Telemetry events, by kind and whether they were kept."}, []string{"kind", "result"}),
		Dropped: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_events_dropped_total",
			Help: "Telemetry events dropped by validation, by reason."}, []string{"reason"}),
		Crashes: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_crash_reports_total",
			Help: "Crash reports received, by outcome."}, []string{"result"}),
		CrashKinds: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_crash_reports_stored_total",
			Help: "Crash reports stored, by kind."}, []string{"kind"}),
		NewGroups: prometheus.NewCounter(prometheus.CounterOpts{Name: "telemetry_crash_groups_created_total",
			Help: "Crash groups created."}),
		Regressions: prometheus.NewCounter(prometheus.CounterOpts{Name: "telemetry_crash_regressions_total",
			Help: "Resolved crash groups reopened by a report from a newer version."}),
		LogsDropped: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_crash_logs_dropped_total",
			Help: "Crash logs not stored although the report was, by reason."}, []string{"reason"}),
		LogsEvicted: prometheus.NewCounter(prometheus.CounterOpts{Name: "telemetry_crash_logs_evicted_total",
			Help: "Crash logs deleted early to keep the volume under its high-water mark."}),
		Busy: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_busy_total",
			Help: "Uploads refused because the service was already processing its maximum."}, []string{"kind"}),
		Limited: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_limited_total",
			Help: "Requests refused by the per-player rate limit or daily quota."}, []string{"scope", "reason"}),
		SweepSteps: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_sweep_steps_total",
			Help: "Retention sweep steps, by step and result."}, []string{"step", "result"}),
		SweepDeleted: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "telemetry_sweep_deleted_total",
			Help: "Rows, partitions and files removed by the retention sweep, by table."}, []string{"table"}),
		SweepLast: prometheus.NewGauge(prometheus.GaugeOpts{Name: "telemetry_sweep_last_run_timestamp_seconds",
			Help: "Unix time the retention sweep last finished a pass."}),
		LogBytes: prometheus.NewGauge(prometheus.GaugeOpts{Name: "telemetry_log_volume_bytes",
			Help: "Bytes of crash logs on the service volume."}),
		LogBytesMax: prometheus.NewGauge(prometheus.GaugeOpts{Name: "telemetry_log_volume_max_bytes",
			Help: "The cap on crash log bytes."}),
		GroupsOpen: prometheus.NewGauge(prometheus.GaugeOpts{Name: "telemetry_crash_groups_open",
			Help: "Crash groups with status open."}),
		GroupsRegressed: prometheus.NewGauge(prometheus.GaugeOpts{Name: "telemetry_crash_groups_regressed_open",
			Help: "Open crash groups that are regressions."}),
		Sessions30d: prometheus.NewGauge(prometheus.GaugeOpts{Name: "telemetry_sessions_30d",
			Help: "Sessions started in the last 30 days, from the rollup."}),
		CrashEventsTotal: prometheus.NewGauge(prometheus.GaugeOpts{Name: "telemetry_crash_events_stored",
			Help: "Crash events currently stored."}),
	}
	m.LogBytesMax.Set(float64(logBytesMax))
	return m
}

// Collectors lists everything for registration.
func (m *Metrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.Batches, m.Events, m.Dropped, m.Crashes, m.CrashKinds, m.NewGroups, m.Regressions,
		m.LogsDropped, m.LogsEvicted, m.Busy, m.Limited, m.SweepSteps, m.SweepDeleted, m.SweepLast, m.LogBytes, m.LogBytesMax,
		m.GroupsOpen, m.GroupsRegressed, m.Sessions30d, m.CrashEventsTotal}
}

// Deleted implements sweep.Recorder.
func (m *Metrics) Deleted(table string, n int64) {
	if n > 0 {
		m.SweepDeleted.WithLabelValues(table).Add(float64(n))
	}
}

// Step implements sweep.Recorder.
func (m *Metrics) Step(step string, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.SweepSteps.WithLabelValues(step, result).Inc()
}

// Finished implements sweep.Recorder.
func (m *Metrics) Finished(at time.Time, g store.Gauges, haveGauges bool, logBytes int64) {
	m.SweepLast.Set(float64(at.Unix()))
	m.LogBytes.Set(float64(logBytes))
	if haveGauges {
		m.GroupsOpen.Set(float64(g.OpenGroups))
		m.GroupsRegressed.Set(float64(g.RegressedOpen))
		m.Sessions30d.Set(float64(g.Sessions30d))
		m.CrashEventsTotal.Set(float64(g.CrashEventRows))
	}
}
