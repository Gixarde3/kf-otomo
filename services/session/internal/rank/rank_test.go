package rank

import (
	"strings"
	"testing"
)

// TestDefaultsAreOneTierAndOneRuleType pins the compiled-in policy: with no session.rank
// published Session invents no thresholds, so every player is in the one tier at zero and
// points accumulate against it.
func TestDefaultsAreOneTierAndOneRuleType(t *testing.T) {
	d := Defaults()

	if got := d.Tiers(); len(got) != 1 || got[0] != (Tier{Key: "bronze", MinPoints: 0}) {
		t.Errorf("Defaults().Tiers() = %+v, want one bronze tier at zero", got)
	}
	if got := d.RuleTypes(); len(got) != 1 || got[0] != defaultRuleType {
		t.Errorf("Defaults().RuleTypes() = %v, want [%s]", got, defaultRuleType)
	}
	if got := d.LowestTier(); got != "bronze" {
		t.Errorf("LowestTier() = %q, want bronze", got)
	}
	// Every total, however large, is in the only tier there is.
	for _, points := range []int{-5, 0, 1, 1_000_000} {
		if got := d.TierFor(points); got != "bronze" {
			t.Errorf("TierFor(%d) = %q, want bronze", points, got)
		}
	}
}

// ladder is the document most of these tests parse: two thresholds, so a delta can cross
// one.
const ladder = `{
  "rule_types": ["ranked", "casual"],
  "tiers": [
    {"key": "bronze", "min_points": 0},
    {"key": "silver", "min_points": 1000},
    {"key": "gold",   "min_points": 2500}
  ]
}`

func TestParseTakesTheLadderAndItsRuleTypes(t *testing.T) {
	table, err := Parse([]byte(ladder))
	if err != nil {
		t.Fatal(err)
	}
	if got := table.RuleTypes(); len(got) != 2 || got[0] != "ranked" || got[1] != "casual" {
		t.Errorf("RuleTypes() = %v, want [ranked casual]", got)
	}
	if !table.KnowsRuleType("casual") || table.KnowsRuleType("hardcore") {
		t.Errorf("KnowsRuleType does not follow the document: casual=%v hardcore=%v",
			table.KnowsRuleType("casual"), table.KnowsRuleType("hardcore"))
	}
	if got := table.LowestTier(); got != "bronze" {
		t.Errorf("LowestTier() = %q, want bronze", got)
	}

	// The boundary is the tier's own min_points: the points it starts at are in it, one
	// less is not.
	for _, c := range []struct {
		points int
		want   string
	}{
		{-10, "bronze"},
		{0, "bronze"},
		{999, "bronze"},
		{1000, "silver"},
		{2499, "silver"},
		{2500, "gold"},
		{1_000_000, "gold"},
	} {
		if got := table.TierFor(c.points); got != c.want {
			t.Errorf("TierFor(%d) = %q, want %q", c.points, got, c.want)
		}
	}
}

// TestParseKeepsDefaultsForWhatTheDocumentLeavesOut is the schema's promise, and the same
// one session.rules makes: a section the document does not carry keeps its default.
func TestParseKeepsDefaultsForWhatTheDocumentLeavesOut(t *testing.T) {
	table, err := Parse([]byte(`{"tiers":[{"key":"start","min_points":0}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := table.Tiers(); len(got) != 1 || got[0].Key != "start" {
		t.Errorf("Tiers() = %+v, want the document's one tier", got)
	}
	if got := table.RuleTypes(); len(got) != 1 || got[0] != defaultRuleType {
		t.Errorf("RuleTypes() = %v, want the default [%s] kept", got, defaultRuleType)
	}
}

// TestTiersIsACopy keeps a caller from changing the policy every request is read against by
// writing into a slice it was handed.
func TestTiersIsACopy(t *testing.T) {
	table, err := Parse([]byte(ladder))
	if err != nil {
		t.Fatal(err)
	}
	table.Tiers()[0].Key = "mutated"
	table.RuleTypes()[0] = "mutated"
	if table.TierFor(0) != "bronze" || !table.KnowsRuleType("ranked") {
		t.Error("a caller's write to Tiers() or RuleTypes() changed the table")
	}
}

// TestParseRefusesADocumentThatBreaksTheLadder covers every rule validate states. Each case
// names the problem it expects so a failure says which check stopped working rather than
// only that one did.
func TestParseRefusesADocumentThatBreaksTheLadder(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		problem string
	}{
		{
			name:    "no tiers",
			doc:     `{"tiers":[]}`,
			problem: "tiers is empty",
		},
		{
			name:    "the first tier does not start at zero",
			doc:     `{"tiers":[{"key":"silver","min_points":100}]}`,
			problem: "want 0",
		},
		{
			name:    "a tier starts before the one before it",
			doc:     `{"tiers":[{"key":"bronze","min_points":0},{"key":"silver","min_points":100},{"key":"gold","min_points":50}]}`,
			problem: "does not start after",
		},
		{
			name:    "two tiers share a key",
			doc:     `{"tiers":[{"key":"bronze","min_points":0},{"key":"bronze","min_points":100}]}`,
			problem: "used twice",
		},
		{
			name:    "a key is not a slug",
			doc:     `{"tiers":[{"key":"Bronze I","min_points":0}]}`,
			problem: "not a lower-case slug",
		},
		{
			name:    "points are negative",
			doc:     `{"tiers":[{"key":"bronze","min_points":0},{"key":"silver","min_points":-1}]}`,
			problem: "want 0 or more",
		},
		{
			name:    "no rule types",
			doc:     `{"rule_types":[],"tiers":[{"key":"bronze","min_points":0}]}`,
			problem: "rule_types is empty",
		},
		{
			name:    "a rule type is listed twice",
			doc:     `{"rule_types":["ranked","ranked"],"tiers":[{"key":"bronze","min_points":0}]}`,
			problem: "listed twice",
		},
		{
			name:    "a field the document does not define",
			doc:     `{"ladder":[{"key":"bronze","min_points":0}]}`,
			problem: "unknown field",
		},
		{
			name:    "trailing data",
			doc:     `{"tiers":[{"key":"bronze","min_points":0}]} {}`,
			problem: "trailing data",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.doc))
			if err == nil {
				t.Fatal("Parse accepted the document")
			}
			if !strings.Contains(err.Error(), tt.problem) {
				t.Errorf("error = %v, want it to mention %q", err, tt.problem)
			}
		})
	}
}

// TestOutcomeLimitsAreParsedPerRuleTypeAndChecked: a limit belongs to a declared outcome, an
// override replaces the limits wholesale like the other keys, and a limit on an outcome the
// policy does not declare is refused.
func TestOutcomeLimitsAreParsedPerRuleTypeAndChecked(t *testing.T) {
	table, err := Parse([]byte(`{
	  "rule_types": ["ranked", "casual"],
	  "tiers": [{"key": "bronze", "min_points": 0}, {"key": "gold", "min_points": 1000}],
	  "outcomes": {"win": 50, "loss": -20, "casual_win": 50, "casual_loss": -20},
	  "outcome_limits": {"casual_win": 1000, "casual_loss": 1000},
	  "rules": {"casual": {"outcome_limits": {"casual_win": 500}}}
	}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if l, ok := table.Policy("ranked").Limit("casual_win"); !ok || l != 1000 {
		t.Errorf("ranked casual_win limit = %d, %v", l, ok)
	}
	if _, ok := table.Policy("ranked").Limit("win"); ok {
		t.Error("an outcome without a limit has one")
	}
	if l, ok := table.Policy("casual").Limit("casual_win"); !ok || l != 500 {
		t.Errorf("casual override limit = %d, %v", l, ok)
	}
	if _, ok := table.Policy("casual").Limit("casual_loss"); ok {
		t.Error("an override's limits did not replace the top level's wholesale")
	}

	for name, doc := range map[string]string{
		"undeclared outcome": `{"rule_types": ["ranked"], "tiers": [{"key": "a", "min_points": 0}], "outcomes": {"win": 1}, "outcome_limits": {"draw": 10}}`,
		"negative limit":     `{"rule_types": ["ranked"], "tiers": [{"key": "a", "min_points": 0}], "outcomes": {"win": 1}, "outcome_limits": {"win": -1}}`,
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestProtectedFloorIsTheHighestFloorTierReached.
func TestProtectedFloorIsTheHighestFloorTierReached(t *testing.T) {
	table, err := Parse([]byte(`{
	  "rule_types": ["ranked"],
	  "tiers": [{"key": "c", "min_points": 0}, {"key": "s", "min_points": 1000, "floor": true},
	            {"key": "s2", "min_points": 2000}, {"key": "m", "min_points": 3000, "floor": true}]
	}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	for points, want := range map[int]int{0: 0, 999: 0, 1000: 1000, 2500: 1000, 3000: 3000, 9000: 3000} {
		if got := table.ProtectedFloor(points); got != want {
			t.Errorf("ProtectedFloor(%d) = %d, want %d", points, got, want)
		}
	}
}
