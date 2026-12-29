// Package experiment holds what an A/B experiment is (design/37-experiments.md): the
// definitions staff publish in the `experiments` config namespace, the rules a definition must
// keep beyond what its JSON Schema says, and the deterministic assignment of a player to a
// variant.
//
// The package and its stats subpackage import nothing else from the config service, so a
// second service that needs them (Session, to assign players) can copy the files as they are
// and keep them identical with ci/scripts/shared-package-drift.sh. assign.go alone imports
// nothing but the standard library.
package experiment

import (
	"time"
)

// Namespace is the config namespace experiment definitions are published in.
const Namespace = "experiments"

// Document is the whole `experiments` namespace document.
type Document struct {
	Experiments []Definition `json:"experiments"`
}

// Definition is one experiment.
type Definition struct {
	// ID names the experiment in assignments, metrics and logs. Unique in the document.
	ID          string `json:"id"`
	Description string `json:"description,omitempty"`
	// Salt keys the assignment hash. Two experiments with different salts assign players
	// independently; changing an experiment's salt reassigns every player in it.
	Salt string `json:"salt"`
	// Variants in declaration order. The first is the control every other is compared with.
	Variants []Variant `json:"variants"`
	// Eligibility is a CEL expression over the player that decides who may be enrolled. Empty
	// means every player. It is compiled when a draft is saved (eligibility.go names the
	// environment) and evaluated with Eligibility.Eligible when a player is assigned.
	Eligibility string    `json:"eligibility,omitempty"`
	StartsAt    time.Time `json:"starts_at"`
	EndsAt      time.Time `json:"ends_at"`
	// Metrics the experiment is judged on, from the fixed list in metrics.go. The first is the
	// primary metric.
	Metrics []string `json:"metrics"`
	// MinimumDetectableEffect is the effect the experiment is sized to find.
	MinimumDetectableEffect Effect `json:"minimum_detectable_effect"`
	// ExpectedPlayers is how many eligible players the experiment expects to see while it runs,
	// across all variants and the unassigned buckets. Optional; when set, a definition whose
	// smallest variant could not reach the sample size its minimum detectable effect needs is
	// refused.
	ExpectedPlayers int64 `json:"expected_players,omitempty"`
	// Targets names the configuration the variants change, as "namespace" or
	// "namespace:/json/pointer". Optional and informative, except that gacha rates and loot
	// tables may not be named (design/37 §8): see ForbiddenTarget.
	Targets []string `json:"targets,omitempty"`
}

// Variant is one arm of an experiment.
type Variant struct {
	ID string `json:"id"`
	// Weight is the number of buckets (of Buckets) this variant owns.
	Weight      int    `json:"weight"`
	Description string `json:"description,omitempty"`
}

// Effect is the change an experiment is sized to detect in one of its metrics.
type Effect struct {
	// Metric is one of the experiment's metrics.
	Metric string `json:"metric"`
	// Baseline is the control's expected value: a rate in (0, 1) for a proportion metric, a
	// mean for a mean metric.
	Baseline float64 `json:"baseline"`
	// StandardDeviation is the per-player standard deviation of a mean metric. Required for a
	// mean metric, refused for a proportion (whose spread follows from its rate).
	StandardDeviation float64 `json:"standard_deviation,omitempty"`
	// Absolute is the smallest change worth detecting, in the metric's own unit (0.02 is two
	// percentage points of retention). Positive; the test is two-sided either way.
	Absolute float64 `json:"absolute"`
	// Alpha is the two-sided significance level. 0 means DefaultAlpha.
	Alpha float64 `json:"alpha,omitempty"`
	// Power is the probability of detecting an effect of size Absolute. 0 means DefaultPower.
	Power float64 `json:"power,omitempty"`
}

// The planning defaults for an Effect that leaves alpha or power out.
const (
	DefaultAlpha = 0.05
	DefaultPower = 0.80
)

// AlphaOrDefault is e.Alpha, or DefaultAlpha when it is unset.
func (e Effect) AlphaOrDefault() float64 {
	if e.Alpha == 0 {
		return DefaultAlpha
	}
	return e.Alpha
}

// PowerOrDefault is e.Power, or DefaultPower when it is unset.
func (e Effect) PowerOrDefault() float64 {
	if e.Power == 0 {
		return DefaultPower
	}
	return e.Power
}

// Limits a definition is held to. The schema states the same numbers; they are here too so the
// rules and the documentation can name them.
const (
	MaxExperiments       = 100
	MaxVariants          = 20
	MaxEligibilityLength = 4096 // characters, as JSON Schema maxLength counts them
	MinSaltLength        = 8
	MaxSaltLength        = 128
	MaxTargets           = 32
)
