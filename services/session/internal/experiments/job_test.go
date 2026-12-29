package experiments

import (
	"context"
	"math"
	"sort"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/experiment"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// memStore is the job's store in memory.
type memStore struct {
	enrollments []store.Enrollment
	saved       store.ExperimentHistory
}

func (m *memStore) Enrollments(_ context.Context, _ string, until time.Time, after uuid.UUID, limit int) ([]store.Enrollment, error) {
	sort.Slice(m.enrollments, func(i, j int) bool {
		return m.enrollments[i].PlayerID.String() < m.enrollments[j].PlayerID.String()
	})
	var out []store.Enrollment
	for _, e := range m.enrollments {
		if e.PlayerID.String() > after.String() && e.EnrolledAt.Before(until) && len(out) < limit {
			out = append(out, e)
		}
	}
	return out, nil
}

func (m *memStore) SaveExperimentDay(_ context.Context, exp string, day time.Time, enrolled []store.EnrollmentCount, metrics []store.MetricAggregate) error {
	for _, e := range enrolled {
		e.Experiment, e.Day = exp, day
		m.saved.Enrollment = append(m.saved.Enrollment, e)
	}
	for _, a := range metrics {
		a.Experiment, a.Day = exp, day
		m.saved.Metrics = append(m.saved.Metrics, a)
	}
	return nil
}

// fakeFacts answers from a per-player table: logins counts sign-ins inside the window from a
// list of sign-in times, economy answers a fixed fact.
type fakeFacts struct {
	signIns map[string][]time.Time
	econ    map[string]EconomyFact
	calls   int
}

func (f *fakeFacts) CountLogins(_ context.Context, ws []FactWindow) ([]int64, error) {
	f.calls++
	out := make([]int64, len(ws))
	for i, w := range ws {
		for _, t := range f.signIns[w.PlayerID] {
			if !t.Before(w.From) && t.Before(w.To) {
				out[i]++
			}
		}
	}
	return out, nil
}

func (f *fakeFacts) EconomyFacts(_ context.Context, ws []FactWindow) ([]EconomyFact, error) {
	out := make([]EconomyFact, len(ws))
	for i, w := range ws {
		out[i] = f.econ[w.PlayerID]
	}
	return out, nil
}

func definition(start time.Time) experiment.Definition {
	return experiment.Definition{
		ID: "tips", Salt: "tips-salt-1",
		Variants: []experiment.Variant{{ID: "control", Weight: 5000}, {ID: "tips", Weight: 5000}},
		StartsAt: start, EndsAt: start.Add(14 * day),
		Metrics:                 []string{"day1_retention", "sessions_per_player", "economy_spend", "match_completion", "day7_retention"},
		MinimumDetectableEffect: experiment.Effect{Metric: "day1_retention", Baseline: 0.3, Absolute: 0.05},
	}
}

// TestJobAggregatesEachPlayerOnceInClosedWindows: a player counts in a metric only when its
// window has closed; day-1 retention is whether a sign-in fell 24 to 48 hours after enrollment;
// sessions count the enrolling one; economy facts are summed per variant.
func TestJobAggregatesEachPlayerOnceInClosedWindows(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := start.Add(10 * day)
	d := definition(start)

	st := &memStore{}
	facts := &fakeFacts{signIns: map[string][]time.Time{}, econ: map[string]EconomyFact{}}
	add := func(variant string, enrolled time.Time, signIns []time.Duration, econ EconomyFact) uuid.UUID {
		id := uuid.NewV7()
		st.enrollments = append(st.enrollments, store.Enrollment{PlayerID: id, Variant: variant, EnrolledAt: enrolled})
		for _, s := range signIns {
			facts.signIns[id.String()] = append(facts.signIns[id.String()], enrolled.Add(s))
		}
		facts.econ[id.String()] = econ
		return id
	}
	// Control: one returns on day 1 (30 h) and plays a match; one does not return.
	add("control", start, []time.Duration{30 * time.Hour}, EconomyFact{Spent: 100, Matches: 2})
	add("control", start, nil, EconomyFact{})
	// Treatment: both return on day 1, one twice more in the week and on day 7.
	add("tips", start, []time.Duration{25 * time.Hour, 50 * time.Hour, 170 * time.Hour}, EconomyFact{Spent: 40})
	add("tips", start.Add(time.Hour), []time.Duration{47 * time.Hour}, EconomyFact{Matches: 1})
	// Enrolled 30 hours ago: counted as enrolled, but no window of it has closed.
	add("tips", now.Add(-30*time.Hour), []time.Duration{time.Hour}, EconomyFact{Spent: 1000})

	job := &Job{Store: st, Defs: Static{&Snapshot{Doc: experiment.Document{Experiments: []experiment.Definition{d}}}},
		Logins: facts, Economy: facts, Now: func() time.Time { return now }}
	if err := job.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := map[string]store.MetricAggregate{}
	for _, m := range st.saved.Metrics {
		got[m.Metric+"/"+m.Variant] = m
		if !m.Day.Equal(now.Truncate(day)) {
			t.Errorf("%s saved under %v, want today", m.Metric, m.Day)
		}
	}
	for _, tt := range []struct {
		key   string
		n     int64
		sum   float64
		sumSq float64
	}{
		{"day1_retention/control", 2, 1, 1},
		{"day1_retention/tips", 2, 2, 2},
		{"sessions_per_player/control", 2, 3, 5}, // 1+1 and 0+1
		{"sessions_per_player/tips", 2, 5, 13},   // 2+1 (170 h is past the week) and 1+1
		{"economy_spend/control", 2, 100, 10000},
		{"economy_spend/tips", 2, 40, 1600},
		{"match_completion/control", 2, 1, 1},
		{"match_completion/tips", 2, 1, 1},
		{"day7_retention/control", 2, 0, 0},
		{"day7_retention/tips", 2, 1, 1},
	} {
		g := got[tt.key]
		if g.N != tt.n || g.Sum != tt.sum || g.SumSq != tt.sumSq {
			t.Errorf("%s = n %d sum %v sum_sq %v, want %d %v %v", tt.key, g.N, g.Sum, g.SumSq, tt.n, tt.sum, tt.sumSq)
		}
	}
	enrolled := map[string]int64{}
	for _, e := range st.saved.Enrollment {
		enrolled[e.Variant] = e.Enrolled
	}
	if enrolled["control"] != 2 || enrolled["tips"] != 3 {
		t.Errorf("enrolled = %v, want control 2 and tips 3", enrolled)
	}
}

func TestJobSkipsExperimentsOutsideTheirComputeWindow(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	d := definition(start)
	for _, now := range []time.Time{start.Add(-time.Hour), d.EndsAt.Add(Tail)} {
		st := &memStore{enrollments: []store.Enrollment{{PlayerID: uuid.NewV7(), Variant: "control", EnrolledAt: start}}}
		job := &Job{Store: st, Defs: Static{&Snapshot{Doc: experiment.Document{Experiments: []experiment.Definition{d}}}},
			Now: func() time.Time { return now }}
		if err := job.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(st.saved.Enrollment) != 0 {
			t.Errorf("at %v the job computed %+v, want nothing", now, st.saved)
		}
	}
}

// history builds days of aggregates for a two-variant proportion experiment: each day adds
// perDay players per variant with the given rates.
func history(days int, perDay [2]int64, rates [2]float64, start time.Time) store.ExperimentHistory {
	var h store.ExperimentHistory
	var n [2]int64
	for i := 0; i < days; i++ {
		dd := start.Add(time.Duration(i) * day)
		for v, name := range []string{"control", "tips"} {
			n[v] += perDay[v]
			x := math.Round(float64(n[v]) * rates[v])
			h.Enrollment = append(h.Enrollment, store.EnrollmentCount{Variant: name, Day: dd, Enrolled: n[v]})
			h.Metrics = append(h.Metrics, store.MetricAggregate{Variant: name, Metric: "day1_retention", Day: dd, N: n[v], Sum: x, SumSq: x})
		}
	}
	return h
}

func TestResultsDecide(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	d := definition(start)
	d.Metrics = []string{"day1_retention"}

	t.Run("no data", func(t *testing.T) {
		r := ComputeResults(d, store.ExperimentHistory{}, start.Add(day))
		if r.Decision != DecisionNoData || r.Status != "running" {
			t.Errorf("decision %s status %s", r.Decision, r.Status)
		}
	})
	t.Run("broken split", func(t *testing.T) {
		r := ComputeResults(d, history(5, [2]int64{300, 200}, [2]float64{0.3, 0.3}, start), start.Add(6*day))
		if r.SRM == nil || !r.SRM.Mismatch || r.Decision != DecisionDoNotRead {
			t.Errorf("SRM %+v decision %s, want a mismatch and do_not_read", r.SRM, r.Decision)
		}
	})
	t.Run("clear effect stops early", func(t *testing.T) {
		r := ComputeResults(d, history(10, [2]int64{200, 200}, [2]float64{0.30, 0.40}, start), start.Add(11*day))
		c := r.Metrics[0].Comparisons[0]
		if r.Decision != DecisionStopEarly || !c.Significant || c.Sequential == nil || !c.Sequential.Reject {
			t.Errorf("decision %s comparison %+v", r.Decision, c)
		}
		if math.Abs(c.Difference-0.10) > 0.001 {
			t.Errorf("difference %v, want 0.10", c.Difference)
		}
	})
	t.Run("underpowered at the end", func(t *testing.T) {
		r := ComputeResults(d, history(5, [2]int64{20, 20}, [2]float64{0.30, 0.31}, start), d.EndsAt.Add(day))
		ss := r.Metrics[0].SampleSize
		if r.Decision != DecisionUnderpowered || ss == nil || ss.Reached || ss.NeededPerVariant != 1374 {
			t.Errorf("decision %s sample size %+v, want underpowered short of 1374", r.Decision, ss)
		}
	})
	t.Run("reached sample size", func(t *testing.T) {
		r := ComputeResults(d, history(10, [2]int64{150, 150}, [2]float64{0.30, 0.30}, start), start.Add(11*day))
		if r.Decision != DecisionReadResults || !r.Metrics[0].SampleSize.Reached {
			t.Errorf("decision %s, want read_results", r.Decision)
		}
	})
}
