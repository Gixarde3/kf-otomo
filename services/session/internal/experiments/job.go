package experiments

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/experiment"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// The metrics job (design/37 §11.2). Once a run, for every experiment that has started and is
// not long over, it reads the enrolled players (their first exposure), asks the services that
// own the records for each player's facts in that player's measurement windows, and stores one
// aggregate per variant and metric for the day. No per-player value is stored: the aggregates
// are what the results are computed from, and the records they come from stay where they are.
//
// The records, by metric:
//
//	day1_retention, day7_retention, sessions_per_player   Auth's sign-in records
//	match_completion                                      the economy's match records
//	economy_spend                                         the economy's ledger (money paid to a sink)

// FactWindow is one player's measurement window: [From, To).
type FactWindow struct {
	PlayerID string    `json:"player_id"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
}

// EconomyFact is what the economy recorded for one player in one window.
type EconomyFact struct {
	// Spent is the money the player paid into the economy's sinks (spend, purchase, roll and
	// every other paid operation), summed over currencies.
	Spent int64 `json:"spent"`
	// Matches is how many matches the platform recorded the player finishing.
	Matches int64 `json:"matches"`
}

// LoginCounter counts each window's successful sign-ins, in order.
type LoginCounter interface {
	CountLogins(ctx context.Context, windows []FactWindow) ([]int64, error)
}

// EconomyCounter reads each window's economy facts, in order.
type EconomyCounter interface {
	EconomyFacts(ctx context.Context, windows []FactWindow) ([]EconomyFact, error)
}

// JobStore is the part of the store the job uses. *store.DB implements it.
type JobStore interface {
	Enrollments(ctx context.Context, experiment string, until time.Time, after uuid.UUID, limit int) ([]store.Enrollment, error)
	SaveExperimentDay(ctx context.Context, experiment string, day time.Time, enrolled []store.EnrollmentCount, metrics []store.MetricAggregate) error
}

// Job computes the daily aggregates.
type Job struct {
	Store   JobStore
	Defs    Source
	Logins  LoginCounter   // nil leaves the sign-in metrics uncomputed
	Economy EconomyCounter // nil leaves the economy metrics uncomputed
	Log     *slog.Logger
	Now     func() time.Time
}

// pageSize is how many players the job reads and asks about at once.
const pageSize = 500

// Tail is how long after ends_at an experiment is still computed: the longest measurement
// window (day-7 retention closes 192 hours after enrollment), and a day to spare.
const Tail = 9 * 24 * time.Hour

const (
	day  = 24 * time.Hour
	week = 7 * day
)

// RunOnce computes today's aggregates for every experiment that needs them. One experiment's
// failure is logged and does not stop the others.
func (j *Job) RunOnce(ctx context.Context) error {
	now := j.now()
	var firstErr error
	for _, d := range j.Defs.Current().Doc.Experiments {
		if now.Before(d.StartsAt) || !now.Before(d.EndsAt.Add(Tail)) {
			continue
		}
		if err := j.computeOne(ctx, d, now); err != nil {
			j.log().Error("experiment metrics failed", slog.String("experiment", d.ID), slog.Any("error", err))
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// Run calls RunOnce through try (the store's lock) at once and then every interval until ctx
// ends. Of several Session copies the one that takes the lock computes; the others skip that
// tick.
func (j *Job) Run(ctx context.Context, interval time.Duration, try func(context.Context, func(context.Context) error) (bool, error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := try(ctx, j.RunOnce); err != nil && ctx.Err() == nil {
			j.log().Warn("experiment metrics run failed", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type acc struct{ n, sum, sumSq float64 }

func (a *acc) add(v float64) { a.n++; a.sum += v; a.sumSq += v * v }

// ask is one window the job asked about: which metric it feeds and the player's variant.
type ask struct {
	metric, variant string
}

// computeOne computes d's aggregates as of now and stores them under now's UTC day.
func (j *Job) computeOne(ctx context.Context, d experiment.Definition, now time.Time) error {
	enrolled := map[string]int64{}
	sums := map[string]map[string]*acc{} // metric → variant
	for _, m := range d.Metrics {
		sums[m] = map[string]*acc{}
	}
	wants := func(m string) bool { _, ok := sums[m]; return ok }
	add := func(metric, variant string, v float64) {
		a := sums[metric][variant]
		if a == nil {
			a = &acc{}
			sums[metric][variant] = a
		}
		a.add(v)
	}

	after := uuid.Nil()
	for {
		page, err := j.Store.Enrollments(ctx, d.ID, now, after, pageSize)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			break
		}
		after = page[len(page)-1].PlayerID

		var logins, economy []FactWindow
		var loginAsks, economyAsks []ask
		for _, e := range page {
			enrolled[e.Variant]++
			pid, at := e.PlayerID.String(), e.EnrolledAt
			// A player counts in a metric once its window has closed.
			if wants("day1_retention") && !now.Before(at.Add(2*day)) {
				logins = append(logins, FactWindow{pid, at.Add(day), at.Add(2 * day)})
				loginAsks = append(loginAsks, ask{"day1_retention", e.Variant})
			}
			if wants("day7_retention") && !now.Before(at.Add(8*day)) {
				logins = append(logins, FactWindow{pid, at.Add(7 * day), at.Add(8 * day)})
				loginAsks = append(loginAsks, ask{"day7_retention", e.Variant})
			}
			weekClosed := !now.Before(at.Add(week))
			if wants("sessions_per_player") && weekClosed {
				logins = append(logins, FactWindow{pid, at, at.Add(week)})
				loginAsks = append(loginAsks, ask{"sessions_per_player", e.Variant})
			}
			if (wants("match_completion") || wants("economy_spend")) && weekClosed {
				economy = append(economy, FactWindow{pid, at, at.Add(week)})
				economyAsks = append(economyAsks, ask{"", e.Variant})
			}
		}

		if j.Logins != nil && len(logins) > 0 {
			counts, err := j.Logins.CountLogins(ctx, logins)
			if err != nil {
				return fmt.Errorf("sign-in facts: %w", err)
			}
			if len(counts) != len(logins) {
				return fmt.Errorf("sign-in facts: %d answers for %d windows", len(counts), len(logins))
			}
			for i, a := range loginAsks {
				if a.metric == "sessions_per_player" {
					// The enrolling session counts: its sign-in came before the exposure.
					add(a.metric, a.variant, float64(counts[i]+1))
				} else {
					add(a.metric, a.variant, boolValue(counts[i] > 0))
				}
			}
		}
		if j.Economy != nil && len(economy) > 0 {
			facts, err := j.Economy.EconomyFacts(ctx, economy)
			if err != nil {
				return fmt.Errorf("economy facts: %w", err)
			}
			if len(facts) != len(economy) {
				return fmt.Errorf("economy facts: %d answers for %d windows", len(facts), len(economy))
			}
			for i, f := range facts {
				v := economyAsks[i].variant
				if wants("match_completion") {
					add("match_completion", v, boolValue(f.Matches > 0))
				}
				if wants("economy_spend") {
					add("economy_spend", v, float64(f.Spent))
				}
			}
		}
		if len(page) < pageSize {
			break
		}
	}

	var counts []store.EnrollmentCount
	for _, v := range d.Variants {
		counts = append(counts, store.EnrollmentCount{Variant: v.ID, Enrolled: enrolled[v.ID]})
	}
	var aggs []store.MetricAggregate
	for _, m := range d.Metrics {
		if !j.computes(m) {
			continue
		}
		for _, v := range d.Variants {
			a := sums[m][v.ID]
			if a == nil {
				a = &acc{}
			}
			aggs = append(aggs, store.MetricAggregate{Variant: v.ID, Metric: m, N: int64(a.n), Sum: a.sum, SumSq: a.sumSq})
		}
	}
	return j.Store.SaveExperimentDay(ctx, d.ID, now.UTC().Truncate(day), counts, aggs)
}

// computes reports whether this job has the source metric m is computed from.
func (j *Job) computes(m string) bool {
	switch m {
	case "day1_retention", "day7_retention", "sessions_per_player":
		return j.Logins != nil
	case "match_completion", "economy_spend":
		return j.Economy != nil
	}
	return false
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func (j *Job) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

func (j *Job) log() *slog.Logger {
	if j.Log != nil {
		return j.Log
	}
	return slog.Default()
}
