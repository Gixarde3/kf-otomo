// Package metrics is the Matchmaker's half of 03-matchmaker §10: the series an operator reads to
// tell whether players are waiting, matched, or waiting for nothing, and the ones the alerts in
// deploy/observability/alerts.yml are written against.
//
// The series live here rather than in the packages that observe them because several of them are
// written from more than one place (a match ends through the Allocator's callback and through
// the repair pass, and both count matchmaker_matches_total{result="ended"}), and one owner keeps
// one name, one help text and one label set per series. formation_attempts_total and the rules
// series stay with their packages: each has exactly one writer.
//
// No label carries an identity. pool is the rules' pool id, and every other label is one of the
// fixed words below, so the cardinality is the number of pools times a handful.
package metrics

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// The outcome label of matchmaker_queue_wait_seconds: how a party's wait ended.
const (
	WaitMatched = "matched"
	WaitTimeout = "timeout"
)

// The result label of matchmaker_matches_total.
const (
	// MatchFormed: the match was written active.
	MatchFormed = "formed"
	// MatchAbandoned: parties were claimed for a match and asked a server for, and the match was
	// not written: no capacity, an Allocator that could not be asked, a lost claim.
	MatchAbandoned = "abandoned"
	// MatchEnded: an active match ended, by the Allocator's callback or by the repair pass.
	MatchEnded = "ended"
	// MatchTimeout: a party waited its pool's max_wait and its queue ended (R15).
	MatchTimeout = "timeout"
)

// The kind label of matchmaker_repairs_total: which question the repair pass asked.
const (
	// RepairReservation: did a formation that did not write its match leave a server reserved?
	RepairReservation = "reservation"
	// RepairMatchEnd: is an active match's server still up?
	RepairMatchEnd = "match_end"
)

// The result label of matchmaker_repairs_total.
const (
	// RepairReleased: a reservation nothing was going to use was handed back.
	RepairReleased = "released"
	// RepairNothingHeld: the Allocator held nothing live for the match; nothing to do.
	RepairNothingHeld = "nothing_held"
	// RepairFormed: the match was written after all, and its server is the one it plays on.
	RepairFormed = "formed"
	// RepairLive: the active match's server is still up.
	RepairLive = "live"
	// RepairEnded: the active match's allocation had ended, and the match was ended with it.
	RepairEnded = "ended"
	// RepairUnknown: the Allocator answered that it never held the active match's allocation.
	// Nothing is ended on that answer; see the repair package.
	RepairUnknown = "unknown"
	// RepairRetried: the Allocator could not be asked, or the action failed; it is asked again.
	RepairRetried = "retried"
)

// The type label of matchmaker_events_total: the events this service has Session send.
const (
	EventFound    = "match.found"
	EventFailed   = "match.failed"
	EventReturned = "match.returned"
)

// The result label of matchmaker_events_total.
const (
	EventOK    = "ok"
	EventError = "error"
)

// allocatorResults are matchmaker_allocator_calls_total's labels, the allocation client's words.
var allocatorResults = []string{"created", "existing", "no_capacity", "error"}

// Series holds the counters and histograms. A nil *Series observes nothing, so a worker or a
// handler built without one still does its work.
type Series struct {
	queueWait        *prometheus.HistogramVec
	fillBlocked      *prometheus.CounterVec
	matches          *prometheus.CounterVec
	claimsExpired    prometheus.Counter
	repairs          *prometheus.CounterVec
	events           *prometheus.CounterVec
	allocatorCalls   *prometheus.CounterVec
	allocatorSeconds prometheus.Histogram
}

// New builds the series. The fixed-label ones are created at zero.
func New() *Series {
	s := &Series{
		queueWait: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "matchmaker_queue_wait_seconds",
			Help: "How long a party waited in the queue before it was matched or timed out, by the pool it waited in.",
			// From a fast lane's sub-second match to a slow pool's several-minute max_wait.
			Buckets: []float64{0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300, 600},
		}, []string{"pool", "outcome"}),
		fillBlocked: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "matchmaker_fill_blocked_total",
			Help: "Formation passes that could not fill a match with whole parties (R14).",
		}, []string{"pool"}),
		matches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "matchmaker_matches_total",
			Help: "Matches by result: formed, abandoned before it was written, ended, and queues ended at max_wait.",
		}, []string{"pool", "result"}),
		claimsExpired: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "matchmaker_claims_expired_total",
			Help: "Queue entries returned to the queue because the formation that claimed them did not finish in time.",
		}),
		repairs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "matchmaker_repairs_total",
			Help: "Repair checks by kind (reservation, match_end) and result.",
		}, []string{"kind", "result"}),
		events: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "matchmaker_events_total",
			Help: "Events this service had Session send, by type and whether Session took them.",
		}, []string{"type", "result"}),
		allocatorCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "matchmaker_allocator_calls_total",
			Help: "Reservation calls to the Allocator by result (created, existing, no_capacity, error), retries included.",
		}, []string{"result"}),
		allocatorSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "matchmaker_allocator_calls_seconds",
			Help:    "How long one reservation call to the Allocator took.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		}),
	}
	for _, kind := range []string{RepairReservation, RepairMatchEnd} {
		for _, result := range []string{RepairReleased, RepairNothingHeld, RepairFormed, RepairLive, RepairEnded, RepairUnknown, RepairRetried} {
			s.repairs.WithLabelValues(kind, result).Add(0)
		}
	}
	for _, typ := range []string{EventFound, EventFailed, EventReturned} {
		for _, result := range []string{EventOK, EventError} {
			s.events.WithLabelValues(typ, result).Add(0)
		}
	}
	for _, result := range allocatorResults {
		s.allocatorCalls.WithLabelValues(result).Add(0)
	}
	return s
}

// Collectors is what the server registers.
func (s *Series) Collectors() []prometheus.Collector {
	return []prometheus.Collector{
		s.queueWait, s.fillBlocked, s.matches, s.claimsExpired,
		s.repairs, s.events, s.allocatorCalls, s.allocatorSeconds,
	}
}

// QueueWait records how long a party waited in pool before outcome.
func (s *Series) QueueWait(pool, outcome string, waited time.Duration) {
	if s == nil {
		return
	}
	s.queueWait.WithLabelValues(pool, outcome).Observe(waited.Seconds())
}

// FillBlocked counts a pass over pool that could not fill a match.
func (s *Series) FillBlocked(pool string) {
	if s == nil {
		return
	}
	s.fillBlocked.WithLabelValues(pool).Inc()
}

// Match counts one match result in pool.
func (s *Series) Match(pool, result string) {
	if s == nil {
		return
	}
	s.matches.WithLabelValues(pool, result).Inc()
}

// ClaimsExpired counts entries returned to the queue by the expired-claim sweep.
func (s *Series) ClaimsExpired(n int) {
	if s == nil || n <= 0 {
		return
	}
	s.claimsExpired.Add(float64(n))
}

// Repair counts one repair check.
func (s *Series) Repair(kind, result string) {
	if s == nil {
		return
	}
	s.repairs.WithLabelValues(kind, result).Inc()
}

// Event counts one event this service had Session send, by whether it went.
func (s *Series) Event(eventType string, err error) {
	if s == nil {
		return
	}
	result := EventOK
	if err != nil {
		result = EventError
	}
	s.events.WithLabelValues(eventType, result).Inc()
}

// AllocatorCall counts one reservation call; it is the allocation client's CallObserver.
func (s *Series) AllocatorCall(result string, took time.Duration) {
	if s == nil {
		return
	}
	s.allocatorCalls.WithLabelValues(result).Inc()
	s.allocatorSeconds.Observe(took.Seconds())
}

// depthDesc is matchmaker_queue_depth's description.
var depthDesc = prometheus.NewDesc("matchmaker_queue_depth",
	"Parties waiting in each pool's queue, queued or claimed by a formation.", []string{"pool"}, nil)

// depthTimeout bounds the scrape's read, so a slow Postgres costs the scrape this series and not
// the whole /metrics answer.
const depthTimeout = 2 * time.Second

// QueueDepth is matchmaker_queue_depth, read from Postgres when Prometheus scrapes. The queue is
// rows, not process state, so a gauge kept in memory would be wrong for a second instance and
// after a restart; reading the rows is what the queue actually holds. It answers a series for
// every pool the rules name, at zero when nobody waits there, so an alert can see a pool go from
// zero to waiting, and for any pool rows still wait in after the rules dropped it.
type QueueDepth struct {
	read  func(context.Context) (map[string]int, error)
	pools func() []string
	log   *slog.Logger
}

// NewQueueDepth builds the collector from the store's read and the rules' pool ids. pools may
// answer nil before the first rules have loaded.
func NewQueueDepth(read func(context.Context) (map[string]int, error), pools func() []string, log *slog.Logger) *QueueDepth {
	return &QueueDepth{read: read, pools: pools, log: log}
}

// Describe implements prometheus.Collector.
func (d *QueueDepth) Describe(ch chan<- *prometheus.Desc) { ch <- depthDesc }

// Collect implements prometheus.Collector. A read that fails answers no series at all.
func (d *QueueDepth) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), depthTimeout)
	defer cancel()
	depth, err := d.read(ctx)
	if err != nil {
		if d.log != nil {
			d.log.Warn("cannot read the queue depth for a scrape; the series is left out", slog.Any("error", err))
		}
		return
	}
	all := map[string]int{}
	if d.pools != nil {
		for _, pool := range d.pools() {
			all[pool] = 0
		}
	}
	for pool, n := range depth {
		all[pool] = n
	}
	names := make([]string, 0, len(all))
	for pool := range all {
		names = append(names, pool)
	}
	sort.Strings(names)
	for _, pool := range names {
		ch <- prometheus.MustNewConstMetric(depthDesc, prometheus.GaugeValue, float64(all[pool]), pool)
	}
}
