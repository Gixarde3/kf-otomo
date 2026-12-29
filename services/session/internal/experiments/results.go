package experiments

import (
	"errors"
	"math"
	"sort"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/experiment"
	"github.com/otomo-live/otomo/services/session/internal/experiment/stats"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// Results is an experiment's computed results (design/37 §11.3): what the results page shows
// and what the read-only agent tools return. Every number in it comes from the stats package;
// nothing downstream computes a statistic.
type Results struct {
	Experiment string `json:"experiment"`
	// Status is "scheduled" before starts_at, "running" inside the window, "ended" after it.
	Status string `json:"status"`
	// ComputedThrough is the last day the metrics job computed, or "" when it has not run.
	ComputedThrough string `json:"computed_through"`
	// Decision is the one-word reading: see the Decision constants.
	Decision string `json:"decision"`
	// DecisionReason says why, in a sentence a person can repeat.
	DecisionReason string `json:"decision_reason"`

	Enrollment []VariantEnrollment `json:"enrollment"`
	// SRM is the sample-ratio check on the latest enrollment counts; nil when there are too
	// few players to test.
	SRM *stats.SRMResult `json:"srm"`

	Metrics []MetricResult `json:"metrics"`
}

// VariantEnrollment is one variant's enrolled players on the latest computed day.
type VariantEnrollment struct {
	Variant  string `json:"variant"`
	Weight   int    `json:"weight"`
	Enrolled int64  `json:"enrolled"`
}

// MetricResult is one metric's comparison of every treatment with the control.
type MetricResult struct {
	Metric  string `json:"metric"`
	Kind    string `json:"kind"`
	Primary bool   `json:"primary"`
	// Variants is each variant's value: n players, and their rate or mean.
	Variants []VariantValue `json:"variants"`
	// Comparisons are treatment minus control, one per treatment.
	Comparisons []Comparison `json:"comparisons"`
	// SampleSize is the planned sample size and whether the smallest variant has reached it;
	// only on the metric the minimum detectable effect names.
	SampleSize *SampleSize `json:"sample_size,omitempty"`
}

// VariantValue is one variant's value of a metric.
type VariantValue struct {
	Variant string  `json:"variant"`
	N       int64   `json:"n"`
	Value   float64 `json:"value"`
	// StdDev is the sample standard deviation of a mean metric; 0 for a proportion.
	StdDev float64 `json:"std_dev,omitempty"`
}

// Comparison is one treatment against the control on one metric, at the experiment's alpha.
type Comparison struct {
	Variant string `json:"variant"`
	Control string `json:"control"`
	// Difference is treatment minus control in the metric's unit (the effect size), and
	// Relative is that difference over the control's value (0 when the control's is 0).
	Difference float64        `json:"difference"`
	Relative   float64        `json:"relative"`
	Interval   stats.Interval `json:"interval"`
	PValue     float64        `json:"p_value"`
	// Significant is whether the interval excludes zero.
	Significant bool `json:"significant"`
	// Sequential is the always-valid test over every computed day (proportion metrics only).
	Sequential *stats.Look `json:"sequential,omitempty"`
	// Error is set instead of the numbers when the comparison cannot be made yet (too few
	// players in a variant).
	Error string `json:"error,omitempty"`
}

// SampleSize is the plan against what has been reached.
type SampleSize struct {
	NeededPerVariant int64 `json:"needed_per_variant"`
	SmallestVariantN int64 `json:"smallest_variant_n"`
	Reached          bool  `json:"reached"`
}

// The decisions, in the order they are considered.
const (
	DecisionNoData       = "no_data"      // the job has computed nothing yet
	DecisionDoNotRead    = "do_not_read"  // sample-ratio mismatch: find the cause first
	DecisionStopEarly    = "stop_early"   // the sequential test found the planned metric's effect
	DecisionReadResults  = "read_results" // ended or reached its sample size: read the fixed test
	DecisionKeepRunning  = "keep_running" // nothing conclusive and the plan is not complete
	DecisionUnderpowered = "underpowered" // ended short of its sample size: a null result means little
)

// ErrNoExperiment is ComputeResults' answer for an id the definitions do not hold.
var ErrNoExperiment = errors.New("experiments: no such experiment")

// ComputeResults reads d's computed days and turns them into Results at now.
func ComputeResults(d experiment.Definition, h store.ExperimentHistory, now time.Time) Results {
	res := Results{Experiment: d.ID, Status: status(d, now)}
	alpha := d.MinimumDetectableEffect.AlphaOrDefault()

	// The latest day with enrollment counts is the day every number below is read on.
	var last time.Time
	for _, e := range h.Enrollment {
		if e.Day.After(last) {
			last = e.Day
		}
	}
	enrolled := map[string]int64{}
	for _, e := range h.Enrollment {
		if e.Day.Equal(last) {
			enrolled[e.Variant] = e.Enrolled
		}
	}
	counts := make([]int64, len(d.Variants))
	weights := make([]int64, len(d.Variants))
	var total int64
	for i, v := range d.Variants {
		res.Enrollment = append(res.Enrollment, VariantEnrollment{Variant: v.ID, Weight: v.Weight, Enrolled: enrolled[v.ID]})
		counts[i], weights[i] = enrolled[v.ID], int64(v.Weight)
		total += enrolled[v.ID]
	}
	if !last.IsZero() {
		res.ComputedThrough = last.Format(time.DateOnly)
	}
	if total > 0 {
		if srm, err := stats.SampleRatioMismatch(counts, weights); err == nil {
			res.SRM = &srm
		}
	}

	// Metric rows by metric, then day, then variant.
	byMetric := map[string]map[time.Time]map[string]store.MetricAggregate{}
	for _, m := range h.Metrics {
		if byMetric[m.Metric] == nil {
			byMetric[m.Metric] = map[time.Time]map[string]store.MetricAggregate{}
		}
		if byMetric[m.Metric][m.Day] == nil {
			byMetric[m.Metric][m.Day] = map[string]store.MetricAggregate{}
		}
		byMetric[m.Metric][m.Day][m.Variant] = m
	}

	var planned *MetricResult
	for i, name := range d.Metrics {
		def, ok := experiment.LookupMetric(name)
		if !ok || len(d.Variants) < 2 {
			continue
		}
		mr := MetricResult{Metric: name, Kind: string(def.Kind), Primary: i == 0}
		days := byMetric[name]
		latest := latestDay(days)
		control := d.Variants[0].ID
		ctl := days[latest][control]
		for _, v := range d.Variants {
			agg := days[latest][v.ID]
			mr.Variants = append(mr.Variants, VariantValue{Variant: v.ID, N: agg.N, Value: mean(agg), StdDev: math.Sqrt(variance(agg))})
		}
		for _, v := range d.Variants[1:] {
			mr.Comparisons = append(mr.Comparisons, compare(def.Kind, control, ctl, v.ID, days[latest][v.ID], alpha, d, name, days))
		}
		if d.MinimumDetectableEffect.Metric == name {
			mr.SampleSize = sampleSize(d, def.Kind, mr.Variants)
		}
		res.Metrics = append(res.Metrics, mr)
		if d.MinimumDetectableEffect.Metric == name {
			planned = &res.Metrics[len(res.Metrics)-1]
		}
	}

	res.Decision, res.DecisionReason = decide(res, planned)
	return res
}

func status(d experiment.Definition, now time.Time) string {
	switch {
	case now.Before(d.StartsAt):
		return "scheduled"
	case now.Before(d.EndsAt):
		return "running"
	default:
		return "ended"
	}
}

func latestDay[T any](days map[time.Time]T) time.Time {
	var last time.Time
	for d := range days {
		if d.After(last) {
			last = d
		}
	}
	return last
}

func mean(a store.MetricAggregate) float64 {
	if a.N == 0 {
		return 0
	}
	return a.Sum / float64(a.N)
}

// variance is the unbiased sample variance from the sums, 0 below two players.
func variance(a store.MetricAggregate) float64 {
	if a.N < 2 {
		return 0
	}
	n := float64(a.N)
	v := (a.SumSq - a.Sum*a.Sum/n) / (n - 1)
	if v < 0 { // rounding on a constant sample
		return 0
	}
	return v
}

func compare(kind experiment.Kind, control string, a store.MetricAggregate, variant string, b store.MetricAggregate,
	alpha float64, d experiment.Definition, metric string, days map[time.Time]map[string]store.MetricAggregate) Comparison {
	c := Comparison{Variant: variant, Control: control}
	switch kind {
	case experiment.Proportion:
		r, err := stats.TwoProportions(int64(math.Round(a.Sum)), a.N, int64(math.Round(b.Sum)), b.N, alpha)
		if err != nil {
			c.Error = "too few players in a variant to compare"
			return c
		}
		c.Difference, c.Interval, c.PValue = r.Difference, r.Interval, r.PValue
		if r.RateA > 0 {
			c.Relative = r.Difference / r.RateA
		}
		c.Sequential = sequential(d, metric, control, variant, days)
	case experiment.Mean:
		r, err := stats.Welch(
			stats.Sample{N: a.N, Mean: mean(a), Variance: variance(a)},
			stats.Sample{N: b.N, Mean: mean(b), Variance: variance(b)}, alpha)
		if err != nil {
			c.Error = "too few players in a variant to compare"
			return c
		}
		c.Difference, c.Interval, c.PValue = r.Difference, r.Interval, r.PValue
		if ma := mean(a); ma != 0 {
			c.Relative = r.Difference / ma
		}
	}
	c.Significant = c.Interval.Low > 0 || c.Interval.High < 0
	return c
}

// sequential replays every computed day of one treatment against the control through the
// mixture SPRT (design/37 §6.4). τ is the minimum detectable effect when it is stated for this
// metric; otherwise 0.05, five points of rate. Either is valid; the planned one is most powerful
// against the planned effect.
func sequential(d experiment.Definition, metric, control, variant string, days map[time.Time]map[string]store.MetricAggregate) *stats.Look {
	tau := 0.05
	if d.MinimumDetectableEffect.Metric == metric && d.MinimumDetectableEffect.Absolute > 0 {
		tau = d.MinimumDetectableEffect.Absolute
	}
	sp, err := stats.NewSequentialProportions(d.MinimumDetectableEffect.AlphaOrDefault(), tau)
	if err != nil {
		return nil
	}
	order := make([]time.Time, 0, len(days))
	for day := range days {
		order = append(order, day)
	}
	sort.Slice(order, func(i, j int) bool { return order[i].Before(order[j]) })
	var look *stats.Look
	for _, day := range order {
		a, b := days[day][control], days[day][variant]
		l, err := sp.Observe(int64(math.Round(a.Sum)), a.N, int64(math.Round(b.Sum)), b.N)
		if err != nil {
			continue
		}
		look = &l
	}
	return look
}

func sampleSize(d experiment.Definition, kind experiment.Kind, vs []VariantValue) *SampleSize {
	e := d.MinimumDetectableEffect
	var need int64
	var err error
	switch kind {
	case experiment.Proportion:
		need, err = stats.SampleSizeProportions(e.Baseline, e.Baseline+e.Absolute, e.AlphaOrDefault(), e.PowerOrDefault())
	case experiment.Mean:
		need, err = stats.SampleSizeMeans(e.StandardDeviation, e.Absolute, e.AlphaOrDefault(), e.PowerOrDefault())
	}
	if err != nil {
		return nil
	}
	smallest := int64(-1)
	for i, v := range vs {
		if d.Variants[i].Weight == 0 {
			continue
		}
		if smallest < 0 || v.N < smallest {
			smallest = v.N
		}
	}
	if smallest < 0 {
		smallest = 0
	}
	return &SampleSize{NeededPerVariant: need, SmallestVariantN: smallest, Reached: smallest >= need}
}

func decide(r Results, planned *MetricResult) (string, string) {
	if r.ComputedThrough == "" {
		return DecisionNoData, "The metrics job has not computed this experiment yet."
	}
	if r.SRM != nil && r.SRM.Mismatch {
		return DecisionDoNotRead, "The enrolled counts do not match the variant weights (sample-ratio mismatch, p < 0.001). Find the cause before reading any metric."
	}
	if planned != nil {
		for _, c := range planned.Comparisons {
			if c.Sequential != nil && c.Sequential.Reject {
				return DecisionStopEarly, "The always-valid sequential test on " + planned.Metric + " is conclusive for " + c.Variant + "; the experiment may be stopped and read."
			}
		}
		if planned.SampleSize != nil && planned.SampleSize.Reached {
			return DecisionReadResults, "The smallest variant has reached the planned sample size; read the fixed-sample comparison."
		}
		if r.Status == "ended" {
			return DecisionUnderpowered, "The experiment ended before the smallest variant reached the planned sample size; a difference it did not find may still exist."
		}
	} else if r.Status == "ended" {
		return DecisionReadResults, "The experiment has ended; read the fixed-sample comparison."
	}
	return DecisionKeepRunning, "Nothing is conclusive yet and the planned sample size is not reached."
}
