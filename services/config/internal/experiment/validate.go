package experiment

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/experiment/stats"
)

// Problem is one rule a document breaks, located by a JSON Pointer into it. It has the shape
// of the config service's schema.Issue so the namespace rule can pass it through as it is.
type Problem struct {
	Pointer string `json:"pointer"`
	Message string `json:"message"`
}

// Validate checks the rules of an `experiments` document that its JSON Schema cannot state
// (design/37 §4.2). The schema checks every value on its own: types, lengths, bounds, the
// metric names, the target syntax. This checks what spans values:
//
//   - experiment ids are unique, and so are salts (two experiments with one salt put the same
//     players in the same buckets, so their variants are confounded);
//   - variant ids are unique within an experiment, and its weights add up to between 1 and
//     Buckets;
//   - ends_at is after starts_at;
//   - the minimum detectable effect names one of the experiment's metrics and suits its kind:
//     a proportion's baseline and baseline + effect are rates in (0, 1) and it has no standard
//     deviation; a mean has a positive standard deviation;
//   - when expected_players is given, the smallest variant's share of it reaches the sample size
//     the minimum detectable effect needs;
//   - no target names gacha rates or loot tables (ForbiddenTarget);
//   - the eligibility expression compiles in its typed environment, answers a bool and fits its
//     cost budget (CompileEligibility).
//
// Like every namespace rule it tolerates a document that does not satisfy the schema (a draft
// is work in progress): a member it cannot read is skipped, never reported, because shape
// errors are the schema's to report.
func Validate(doc []byte) []Problem {
	var root struct {
		Experiments []json.RawMessage `json:"experiments"`
	}
	if json.Unmarshal(doc, &root) != nil {
		return nil
	}
	var problems []Problem
	ids := map[string]int{}
	salts := map[string]int{}
	for i, raw := range root.Experiments {
		problems = append(problems, validateOne(i, raw, ids, salts)...)
	}
	return problems
}

// rawDefinition is a Definition with every member optional, so a draft missing one is still
// checked on the rest.
type rawDefinition struct {
	ID       *string `json:"id"`
	Salt     *string `json:"salt"`
	Variants []struct {
		ID     *string `json:"id"`
		Weight *int64  `json:"weight"`
	} `json:"variants"`
	StartsAt        *string         `json:"starts_at"`
	EndsAt          *string         `json:"ends_at"`
	Metrics         []string        `json:"metrics"`
	Effect          json.RawMessage `json:"minimum_detectable_effect"`
	ExpectedPlayers *int64          `json:"expected_players"`
}

type rawEffect struct {
	Metric            *string  `json:"metric"`
	Baseline          *float64 `json:"baseline"`
	StandardDeviation *float64 `json:"standard_deviation"`
	Absolute          *float64 `json:"absolute"`
	Alpha             *float64 `json:"alpha"`
	Power             *float64 `json:"power"`
}

func validateOne(i int, raw json.RawMessage, ids, salts map[string]int) []Problem {
	base := fmt.Sprintf("/experiments/%d", i)
	var problems []Problem
	add := func(ptr, format string, args ...any) {
		problems = append(problems, Problem{Pointer: base + ptr, Message: fmt.Sprintf(format, args...)})
	}

	// Targets are read on their own, so a target list the rest of the struct cannot decode
	// alongside (or the reverse) is still checked.
	var targets struct {
		Targets []json.RawMessage `json:"targets"`
	}
	if json.Unmarshal(raw, &targets) == nil {
		for j, t := range targets.Targets {
			var s string
			if json.Unmarshal(t, &s) != nil {
				continue
			}
			if reason, bad := ForbiddenTarget(s); bad {
				add(fmt.Sprintf("/targets/%d", j), "%s", reason)
			}
		}
	}

	var elig struct {
		Eligibility *string `json:"eligibility"`
	}
	if json.Unmarshal(raw, &elig) == nil && elig.Eligibility != nil {
		if _, err := CompileEligibility(*elig.Eligibility); err != nil {
			add("/eligibility", "%v", err)
		}
	}

	var d rawDefinition
	if json.Unmarshal(raw, &d) != nil {
		return problems
	}

	if d.ID != nil {
		if first, dup := ids[*d.ID]; dup {
			add("/id", "experiment %q is already defined at /experiments/%d", *d.ID, first)
		} else {
			ids[*d.ID] = i
		}
	}
	if d.Salt != nil && *d.Salt != "" {
		if first, dup := salts[*d.Salt]; dup {
			add("/salt", "the salt is already used by /experiments/%d: two experiments with one salt assign the same players to the same buckets, so their variants are confounded; give each experiment its own", first)
		} else {
			salts[*d.Salt] = i
		}
	}

	// Variants: unique ids, a total weight between 1 and Buckets.
	seen := map[string]int{}
	var total int64
	weightsKnown := len(d.Variants) > 0
	minWeight := int64(math.MaxInt64)
	for j, v := range d.Variants {
		if v.ID != nil {
			if first, dup := seen[*v.ID]; dup {
				add(fmt.Sprintf("/variants/%d/id", j), "variant %q is already defined at /variants/%d", *v.ID, first)
			} else {
				seen[*v.ID] = j
			}
		}
		if v.Weight == nil || *v.Weight < 0 || *v.Weight > Buckets {
			weightsKnown = false
			continue
		}
		total += *v.Weight
		minWeight = min(minWeight, *v.Weight)
	}
	if weightsKnown {
		switch {
		case total == 0:
			add("/variants", "the variants' weights add up to 0: no player would be enrolled")
		case total > Buckets:
			add("/variants", "the variants' weights add up to %d, more than the %d buckets there are", total, Buckets)
		}
	}

	// The window.
	if d.StartsAt != nil && d.EndsAt != nil {
		start, errS := time.Parse(time.RFC3339, *d.StartsAt)
		end, errE := time.Parse(time.RFC3339, *d.EndsAt)
		if errS == nil && errE == nil && !end.After(start) {
			add("/ends_at", "ends_at must be after starts_at")
		}
	}

	// The minimum detectable effect, and whether the expected players can reach it.
	var e rawEffect
	if len(d.Effect) == 0 || json.Unmarshal(d.Effect, &e) != nil || e.Metric == nil {
		return problems
	}
	m, known := LookupMetric(*e.Metric)
	if !known {
		return problems // the schema's enum reports it
	}
	if d.Metrics != nil && !slices.Contains(d.Metrics, m.Name) {
		add("/minimum_detectable_effect/metric", "%s is not one of this experiment's metrics", m.Name)
	}
	if e.Baseline == nil || e.Absolute == nil || !(*e.Absolute > 0) {
		return problems
	}
	alpha, power := DefaultAlpha, DefaultPower
	if e.Alpha != nil {
		alpha = *e.Alpha
	}
	if e.Power != nil {
		power = *e.Power
	}
	if !(alpha > 0 && alpha < 1) || !(power > 0 && power < 1) {
		return problems // the schema bounds them
	}

	var need int64
	var mdeAt func(n int64) string
	switch m.Kind {
	case Proportion:
		ok := true
		if e.StandardDeviation != nil {
			add("/minimum_detectable_effect/standard_deviation", "%s is a proportion, whose spread follows from its baseline rate; leave standard_deviation out", m.Name)
			ok = false
		}
		if !(*e.Baseline > 0 && *e.Baseline < 1) {
			add("/minimum_detectable_effect/baseline", "the baseline of %s is a rate and must be between 0 and 1, exclusive", m.Name)
			ok = false
		} else if !(*e.Baseline+*e.Absolute < 1) {
			add("/minimum_detectable_effect/absolute", "baseline + absolute must be below 1: a rate cannot rise to %g", *e.Baseline+*e.Absolute)
			ok = false
		}
		if !ok {
			return problems
		}
		p1, p2 := *e.Baseline, *e.Baseline+*e.Absolute
		n, err := stats.SampleSizeProportions(p1, p2, alpha, power)
		if err != nil {
			return problems
		}
		need = n
		mdeAt = func(n int64) string {
			d, ok, err := stats.MinimumDetectableEffectProportions(p1, n, alpha, power)
			if err != nil || !ok {
				return "no effect at all is detectable with that many"
			}
			return fmt.Sprintf("the smallest detectable effect with that many is %.4g", d)
		}
	case Mean:
		if e.StandardDeviation == nil || !(*e.StandardDeviation > 0) {
			add("/minimum_detectable_effect/standard_deviation", "%s is a mean metric: give its per-player standard_deviation, which the sample size depends on", m.Name)
			return problems
		}
		sd := *e.StandardDeviation
		n, err := stats.SampleSizeMeans(sd, *e.Absolute, alpha, power)
		if err != nil {
			return problems
		}
		need = n
		mdeAt = func(n int64) string {
			d, err := stats.MinimumDetectableEffectMeans(sd, n, alpha, power)
			if err != nil {
				return "no effect at all is detectable with that many"
			}
			return fmt.Sprintf("the smallest detectable effect with that many is %.4g", d)
		}
	}

	if d.ExpectedPlayers == nil || *d.ExpectedPlayers <= 0 || !weightsKnown || total == 0 || total > Buckets {
		return problems
	}
	// The smallest variant decides: every treatment is compared with the control, and the
	// comparison is no stronger than its smaller side. Integer arithmetic, rounding down, so the
	// check never promises a player the traffic will not bring.
	have := *d.ExpectedPlayers / Buckets * minWeight
	have += *d.ExpectedPlayers % Buckets * minWeight / Buckets
	if have < need {
		add("/expected_players",
			"the minimum detectable effect of %g on %s needs %d players in every variant (alpha %g, power %g), but %d expected players give the smallest variant (weight %d of %d) only %d; %s",
			*e.Absolute, m.Name, need, alpha, power, *d.ExpectedPlayers, minWeight, Buckets, have, mdeAt(max(have, 1)))
	}
	return problems
}
