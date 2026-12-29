package api

// Watching for enforcers ahead of ops. An enforcer holding a revision above the snapshot's
// refuses the snapshot as older (design/25-ops-gates.md §8) and keeps enforcing what it
// holds, so a save made meanwhile never reaches players and the save itself answers 200.
// The status route marks such an enforcer; this says it where an operator who is not
// looking at that screen will hear of it: an ERROR in ops's log and the
// ops_enforcers_ahead gauge, which the OpsEnforcerAhead alert watches.

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// AheadCheckEvery is how often AheadWatch compares the enforcer record with the snapshot.
const AheadCheckEvery = 10 * time.Second

// AheadSnapshotMaxAge is the oldest snapshot AheadWatch judges against. A copy whose
// rebuild is failing serves an old snapshot, and an enforcer that fetched a newer one from
// another copy is then above it without anything being wrong with the revisions.
const AheadSnapshotMaxAge = 2 * snapshot.RebuildInterval

// AheadWatch reports enforcers ahead of the snapshot. Safe for concurrent use.
type AheadWatch struct {
	current func() (snapshot.Built, bool)
	seen    *enforcers.Tracker
	log     *slog.Logger
	gauge   prometheus.Gauge

	mu sync.Mutex
	// reported is what was last logged per enforcer: the held and current revision.
	reported map[string][2]int64
}

// NewAheadWatch watches seen against current. log nil means slog.Default.
func NewAheadWatch(current func() (snapshot.Built, bool), seen *enforcers.Tracker, log *slog.Logger) *AheadWatch {
	if log == nil {
		log = slog.Default()
	}
	return &AheadWatch{current: current, seen: seen, log: log, reported: map[string][2]int64{},
		gauge: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "ops_enforcers_ahead",
			Help: "Enforcers seen in the last 90 s holding a snapshot revision above the one ops serves; they refuse the current policy.",
		})}
}

// Collector is the gauge, for the server's registry.
func (a *AheadWatch) Collector() prometheus.Collector { return a.gauge }

// Check compares once and returns how many enforcers are ahead, or -1 when it could not
// judge (no snapshot yet, or one older than AheadSnapshotMaxAge), in which case nothing
// changes. It logs an ERROR when an enforcer becomes ahead or its revisions change while
// it is, and an INFO when it no longer is, so a standing condition is one line, not one
// per check.
func (a *AheadWatch) Check(ctx context.Context, now time.Time) int {
	built, ok := a.current()
	if !ok || now.Sub(built.BuiltAt) > AheadSnapshotMaxAge {
		return -1
	}
	current := built.Snapshot.Revision
	ahead := map[string][2]int64{}
	var entries []enforcers.Entry
	for _, e := range a.seen.Seen(ctx, now) {
		if enforcers.Ahead(e, current, now) {
			ahead[string(e.Role)+"/"+e.Instance] = [2]int64{e.HeldRevision, current}
			entries = append(entries, e)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range entries {
		k := string(e.Role) + "/" + e.Instance
		if a.reported[k] == ahead[k] {
			continue
		}
		a.log.LogAttrs(ctx, slog.LevelError,
			"enforcer is ahead of ops: it holds a snapshot revision above the one ops serves and refuses the current policy",
			slog.String("role", string(e.Role)), slog.String("instance", e.Instance),
			slog.Int64("held_revision", e.HeldRevision), slog.Int64("snapshot_revision", current),
			slog.String("action", "save the maintenance record or the update gate again; ops issues the next revision above every held one"))
	}
	for k, was := range a.reported {
		if _, still := ahead[k]; !still {
			a.log.LogAttrs(ctx, slog.LevelInfo, "enforcer is no longer ahead of ops",
				slog.String("enforcer", k), slog.Int64("held_revision", was[0]), slog.Int64("snapshot_revision", current))
		}
	}
	a.reported = ahead
	a.gauge.Set(float64(len(ahead)))
	return len(ahead)
}

// Run checks every interval until ctx ends.
func (a *AheadWatch) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.Check(ctx, time.Now())
		}
	}
}
