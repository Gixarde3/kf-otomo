package rank

import (
	"strings"
	"testing"
)

// tunedDoc is a document that states every new key, at the top level and in an override.
const tunedDoc = `{
  "rule_types": ["ranked", "casual"],
  "start_points": 200,
  "floor": 100,
  "ceiling": 7500,
  "outcomes": {"win": 50, "loss": -20, "draw": 0},
  "rules": {
    "casual": {"start_points": 0, "floor": 0, "ceiling": 900, "outcomes": {"win": 10}}
  },
  "tiers": [
    {"key": "bronze", "min_points": 0},
    {"key": "silver", "min_points": 1000}
  ]
}`

func TestDefaultsAreTheUntunedPolicy(t *testing.T) {
	for name, table := range map[string]*Table{"Defaults": Defaults(), "a document without the keys": mustParse(t, `{"tiers":[{"key":"bronze","min_points":0}]}`)} {
		p := table.Policy("ranked")
		if p.StartPoints != 0 || p.Floor != 0 || p.Ceiling != nil || len(p.Outcomes) != 0 {
			t.Errorf("%s: policy = %+v, want start 0, floor 0, no ceiling, no outcomes", name, p)
		}
		if got := p.Clamp(-30); got != 0 {
			t.Errorf("%s: Clamp(-30) = %d, want 0", name, got)
		}
		if got := p.Clamp(1 << 30); got != 1<<30 {
			t.Errorf("%s: Clamp(1<<30) = %d, want it unbounded", name, got)
		}
	}
}

func mustParse(t *testing.T, doc string) *Table {
	t.Helper()
	table, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return table
}

func TestParseReadsEveryPolicyKey(t *testing.T) {
	table := mustParse(t, tunedDoc)

	ranked := table.Policy("ranked")
	if ranked.StartPoints != 200 || ranked.Floor != 100 || ranked.Ceiling == nil || *ranked.Ceiling != 7500 {
		t.Errorf("ranked = %+v, want start 200, floor 100, ceiling 7500", ranked)
	}
	if ranked.Outcomes["win"] != 50 || ranked.Outcomes["loss"] != -20 || ranked.Outcomes["draw"] != 0 || len(ranked.Outcomes) != 3 {
		t.Errorf("ranked outcomes = %v, want win 50, loss -20, draw 0", ranked.Outcomes)
	}
	for in, want := range map[int]int{-5: 100, 100: 100, 4000: 4000, 7500: 7500, 9000: 7500} {
		if got := ranked.Clamp(in); got != want {
			t.Errorf("ranked.Clamp(%d) = %d, want %d", in, got, want)
		}
	}
}

// TestAnOverrideReplacesAKeyWholesale: casual states its own start, floor, ceiling and
// outcomes; its outcomes are {win: 10} and not the top level's three merged with it.
func TestAnOverrideReplacesAKeyWholesale(t *testing.T) {
	casual := mustParse(t, tunedDoc).Policy("casual")
	if casual.StartPoints != 0 || casual.Floor != 0 || casual.Ceiling == nil || *casual.Ceiling != 900 {
		t.Errorf("casual = %+v, want start 0, floor 0, ceiling 900", casual)
	}
	if len(casual.Outcomes) != 1 || casual.Outcomes["win"] != 10 {
		t.Errorf("casual outcomes = %v, want only win 10: the map is replaced, not merged", casual.Outcomes)
	}
}

// TestAnOverrideKeepsWhatItDoesNotState: a key the entry leaves out is the top level's.
func TestAnOverrideKeepsWhatItDoesNotState(t *testing.T) {
	table := mustParse(t, `{
	  "rule_types": ["ranked", "casual"],
	  "start_points": 200, "floor": 200, "ceiling": 7500, "outcomes": {"win": 50},
	  "rules": {"casual": {"ceiling": 1000}},
	  "tiers": [{"key": "bronze", "min_points": 0}]}`)
	casual := table.Policy("casual")
	if casual.StartPoints != 200 || casual.Floor != 200 || *casual.Ceiling != 1000 || casual.Outcomes["win"] != 50 {
		t.Errorf("casual = %+v, want the top level's start, floor and outcomes with its own ceiling", casual)
	}
	if got := *table.Policy("ranked").Ceiling; got != 7500 {
		t.Errorf("ranked ceiling = %d, want 7500: an override must not leak into the top level", got)
	}
}

func TestAnEmptyOutcomesOverrideClearsTheOutcomes(t *testing.T) {
	table := mustParse(t, `{
	  "rule_types": ["ranked", "casual"], "outcomes": {"win": 50},
	  "rules": {"casual": {"outcomes": {}}},
	  "tiers": [{"key": "bronze", "min_points": 0}]}`)
	if got := table.Policy("casual").Outcomes; len(got) != 0 {
		t.Errorf("casual outcomes = %v, want none: {} replaces the map", got)
	}
	if got := table.Policy("ranked").Outcomes; got["win"] != 50 {
		t.Errorf("ranked outcomes = %v, want win 50", got)
	}
}

func TestPolicyIsACopy(t *testing.T) {
	table := mustParse(t, tunedDoc)
	p := table.Policy("ranked")
	p.Outcomes["win"] = 9999
	*p.Ceiling = 1
	p.StartPoints = 7
	again := table.Policy("ranked")
	if again.Outcomes["win"] != 50 || *again.Ceiling != 7500 || again.StartPoints != 200 {
		t.Errorf("a caller's write to Policy() changed the table: %+v", again)
	}
}

func TestAFirstTierBelowTheFloorIsFine(t *testing.T) {
	// tiers[0] may begin at or below the floor: every reachable total is in a tier.
	mustParse(t, `{"floor": 300, "start_points": 300, "tiers":[{"key":"bronze","min_points":100}]}`)
	mustParse(t, `{"floor": 300, "start_points": 300, "tiers":[{"key":"bronze","min_points":0}]}`)
}

func TestTierDerivationWithANonZeroStart(t *testing.T) {
	table := mustParse(t, `{"start_points": 200, "floor": 200, "tiers":[
	  {"key":"bronze","min_points":100},{"key":"silver","min_points":300}]}`)
	for points, want := range map[int]string{200: "bronze", 299: "bronze", 300: "silver", 7000: "silver"} {
		if got := table.TierFor(points); got != want {
			t.Errorf("TierFor(%d) = %q, want %q", points, got, want)
		}
	}
}

func TestParseRefusesABadPolicy(t *testing.T) {
	tier := `"tiers":[{"key":"bronze","min_points":0}]`
	tests := []struct {
		name, doc, problem string
	}{
		{"negative start", `{"start_points": -1, ` + tier + `}`, "start_points is -1"},
		{"negative floor", `{"floor": -1, ` + tier + `}`, "floor is -1"},
		{"negative ceiling", `{"ceiling": -1, ` + tier + `}`, "ceiling is -1"},
		{"huge ceiling", `{"ceiling": 2000000000, ` + tier + `}`, "ceiling is 2000000000"},
		{"fractional start", `{"start_points": 1.5, ` + tier + `}`, "start_points"},
		{"string floor", `{"floor": "0", ` + tier + `}`, "floor"},
		{"start below the floor", `{"start_points": 50, "floor": 100, "tiers":[{"key":"bronze","min_points":0}]}`, "floor 100 is above start_points 50"},
		{"start above the ceiling", `{"start_points": 500, "ceiling": 400, ` + tier + `}`, "start_points 500 is above ceiling 400"},
		{"floor above the ceiling", `{"floor": 500, "start_points": 500, "ceiling": 400, ` + tier + `}`, "floor 500 is above ceiling 400"},
		{"first tier above the floor", `{"floor": 0, "tiers":[{"key":"bronze","min_points":50}]}`, "want 0 or less"},
		{"first tier above a raised floor", `{"floor": 100, "start_points": 100, "tiers":[{"key":"bronze","min_points":150}]}`, "want 100 or less"},
		{"outcome name not a slug", `{"outcomes": {"Big Win": 1}, ` + tier + `}`, `outcomes name "Big Win"`},
		{"outcome name empty", `{"outcomes": {"": 1}, ` + tier + `}`, "not a lower-case slug"},
		{"outcome name too long", `{"outcomes": {"a` + strings.Repeat("b", 32) + `": 1}, ` + tier + `}`, "not a lower-case slug"},
		{"outcome delta not an integer", `{"outcomes": {"win": 1.5}, ` + tier + `}`, "outcomes"},
		{"outcome delta out of range", `{"outcomes": {"win": 1000001}, ` + tier + `}`, `outcomes["win"] is 1000001`},
		{"outcome delta out of range negative", `{"outcomes": {"loss": -1000001}, ` + tier + `}`, `outcomes["loss"] is -1000001`},
		{"too many outcomes", `{"outcomes": ` + manyOutcomes(33) + `, ` + tier + `}`, "outcomes has 33 entries"},
		{"override for a rule type that is not listed", `{"rules": {"hardcore": {"floor": 0}}, ` + tier + `}`, `rules["hardcore"] is not one of rule_types`},
		{"override unknown field", `{"rules": {"ranked": {"tier": "x"}}, ` + tier + `}`, "unknown field"},
		{"override start below the inherited floor", `{"floor": 100, "start_points": 100, "rules": {"ranked": {"start_points": 50}}, "tiers":[{"key":"bronze","min_points":0}]}`, `rules["ranked"].floor 100 is above start_points 50`},
		{"override ceiling below the inherited start", `{"start_points": 300, "rules": {"ranked": {"ceiling": 200}}, ` + tier + `}`, `rules["ranked"].start_points 300 is above ceiling 200`},
		{"override floor below the first tier", `{"floor": 100, "start_points": 100, "rules": {"ranked": {"floor": 50, "start_points": 50}}, "tiers":[{"key":"bronze","min_points":100}]}`, `rules["ranked"].tiers[0].min_points is 100, want 50 or less`},
		{"override outcomes out of range", `{"rules": {"ranked": {"outcomes": {"win": 2000000}}}, ` + tier + `}`, `rules["ranked"].outcomes["win"]`},
		{"override outcomes bad name", `{"rules": {"ranked": {"outcomes": {"WIN": 1}}}, ` + tier + `}`, `rules["ranked"].outcomes name "WIN"`},
		{"rules is not an object", `{"rules": [], ` + tier + `}`, "rules"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The shorthand documents above leave rule_types out, so they get the default
			// ["ranked"]; the cases that need two are spelled out.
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

func manyOutcomes(n int) string {
	var b strings.Builder
	b.WriteString("{")
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"o` + strings.Repeat("x", i%5) + string(rune('a'+i/5)) + string(rune('a'+i%26)) + `": 1`)
	}
	b.WriteString("}")
	return b.String()
}

func TestThirtyTwoOutcomesAreAllowed(t *testing.T) {
	mustParse(t, `{"outcomes": `+manyOutcomes(32)+`, "tiers":[{"key":"bronze","min_points":0}]}`)
}

// TestPolicyOfAnUnnamedRuleTypeIsTheTopLevel: asking for a rule type the table does not name
// gets the top-level policy rather than a panic.
func TestPolicyOfAnUnnamedRuleTypeIsTheTopLevel(t *testing.T) {
	p := mustParse(t, tunedDoc).Policy("hardcore")
	if p.StartPoints != 200 {
		t.Errorf("policy = %+v, want the top level's", p)
	}
}
