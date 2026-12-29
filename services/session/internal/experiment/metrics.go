package experiment

// Kind is how a metric is compared between variants.
type Kind string

const (
	// Proportion metrics are a yes or no per enrolled player; variants are compared by their
	// rates (stats.TwoProportions).
	Proportion Kind = "proportion"
	// Mean metrics are a number per enrolled player; variants are compared by their means
	// (stats.Welch).
	Mean Kind = "mean"
)

// Metric is one of the fixed metrics an experiment may be judged on. Every metric is a value
// per enrolled player, measured from the moment that player was first assigned (their
// enrollment), so each player counts once and players are independent — the assumption every
// test in the stats package makes.
type Metric struct {
	Name string
	Kind Kind
	// Definition is the exact meaning, as design/37 §3 and the docs page state it.
	Definition string
}

// The metrics. A new one is added here, in design/37 §3 and in the docs page together; the
// schema's enum is checked against this list by a test.
var metrics = []Metric{
	{
		Name: "day1_retention",
		Kind: Proportion,
		Definition: "Whether the player started a session between 24 and 48 hours after enrollment. " +
			"Players enrolled less than 48 hours before the analysis are left out.",
	},
	{
		Name: "day7_retention",
		Kind: Proportion,
		Definition: "Whether the player started a session between 7 and 8 days (168 to 192 hours) after enrollment. " +
			"Players enrolled less than 8 days before the analysis are left out.",
	},
	{
		Name: "match_completion",
		Kind: Proportion,
		Definition: "Whether the player finished at least one match with a completed result within 7 days of enrollment. " +
			"Counted per player, not per match, so a player who plays many matches does not weigh more.",
	},
	{
		Name:       "sessions_per_player",
		Kind:       Mean,
		Definition: "How many sessions the player started in the 7 days after enrollment, the enrolling session included.",
	},
	{
		Name: "economy_spend",
		Kind: Mean,
		Definition: "The total amount the player spent through the economy (spend, purchase and roll operations) in the 7 days after enrollment, " +
			"summed over every currency. A game whose currencies are not comparable should judge on one that is.",
	},
}

// Metrics returns every metric, in a fixed order.
func Metrics() []Metric {
	out := make([]Metric, len(metrics))
	copy(out, metrics)
	return out
}

// LookupMetric returns the metric called name.
func LookupMetric(name string) (Metric, bool) {
	for _, m := range metrics {
		if m.Name == name {
			return m, true
		}
	}
	return Metric{}, false
}
