// The builder keeps the last good snapshot in memory and rebuilds it on a short
// interval, so a request never waits on Postgres and the snapshot's age is a number an
// alert can watch (ops_snapshot_age_seconds, and the OpsSnapshotBuildStalled alert).

package snapshot

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// RebuildInterval is how often the snapshot is rebuilt from Postgres. A maintenance
// write will also rebuild at once; this is the ceiling on how long any
// change can take to reach the snapshot, well inside an enforcer's 30 s refresh.
const RebuildInterval = 5 * time.Second

// Source reads the rows a snapshot is assembled from, in one consistent read (R58).
// *store.DB satisfies it.
type Source interface {
	ReadSnapshot(ctx context.Context) (Snapshot, error)
}

// Built is one assembled snapshot and the instant it was built.
type Built struct {
	Snapshot Snapshot
	BuiltAt  time.Time
}

// Builder owns the current snapshot. Safe for concurrent use.
type Builder struct {
	source Source
	log    *slog.Logger
	now    func() time.Time

	current atomic.Pointer[Built]

	revision prometheus.Gauge
	age      prometheus.GaugeFunc
}

// NewBuilder returns a builder over source. now is the clock (nil means time.Now).
func NewBuilder(source Source, log *slog.Logger, now func() time.Time) *Builder {
	if log == nil {
		log = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	b := &Builder{source: source, log: log, now: now}
	b.revision = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "ops_snapshot_revision",
		Help: "Revision of the snapshot being served; 0 before the first build.",
	})
	b.age = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "ops_snapshot_age_seconds",
		Help: "Seconds since the snapshot being served was built; 0 before the first build.",
	}, func() float64 {
		cur := b.current.Load()
		if cur == nil {
			return 0
		}
		return b.now().Sub(cur.BuiltAt).Seconds()
	})
	return b
}

// Collectors are the builder's metrics, for the server's registry.
func (b *Builder) Collectors() []prometheus.Collector {
	return []prometheus.Collector{b.revision, b.age}
}

// Current returns the snapshot being served, or false before the first good build.
func (b *Builder) Current() (Built, bool) {
	cur := b.current.Load()
	if cur == nil {
		return Built{}, false
	}
	return *cur, true
}

// Rebuild reads and assembles a new snapshot and swaps it in. On an error the previous
// snapshot stays in force and keeps ageing.
func (b *Builder) Rebuild(ctx context.Context) error {
	s, err := b.source.ReadSnapshot(ctx)
	if err != nil {
		return err
	}
	b.current.Store(&Built{Snapshot: s, BuiltAt: b.now()})
	b.revision.Set(float64(s.Revision))
	return nil
}

// Run rebuilds every interval until ctx ends, logging a failed rebuild once per
// failure streak rather than every tick.
func (b *Builder) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			err := b.Rebuild(ctx)
			switch {
			case err != nil && !failing && ctx.Err() == nil:
				failing = true
				b.log.Warn("snapshot rebuild failed; serving the previous snapshot", slog.Any("error", err))
			case err == nil && failing:
				failing = false
				b.log.Info("snapshot rebuild recovered")
			}
		}
	}
}
