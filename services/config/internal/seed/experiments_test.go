package seed_test

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/experiment"
	"github.com/otomo-live/otomo/services/config/internal/nsrules"
	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/seed"
)

// experimentsDoc wraps one experiment object (written as JSON) in the namespace document.
func experimentsDoc(experiment string) string {
	return `{"experiments":[` + experiment + `]}`
}

const goodExperiment = `{
  "id": "store_layout",
  "description": "Does the new store layout keep players longer?",
  "salt": "store-layout-2026-12",
  "variants": [
    {"id": "control", "weight": 4500, "description": "today's store"},
    {"id": "grid", "weight": 4500, "description": "the grid layout"}
  ],
  "eligibility": "player.platform == \"pc\"",
  "starts_at": "2026-12-01T00:00:00Z",
  "ends_at": "2027-01-05T00:00:00+09:00",
  "metrics": ["day7_retention", "economy_spend", "match_completion"],
  "minimum_detectable_effect": {"metric": "day7_retention", "baseline": 0.12, "absolute": 0.02, "alpha": 0.05, "power": 0.9},
  "expected_players": 40000,
  "targets": ["ui.presentation:/store", "economy.shop:/offers/3"]
}`

// TestExperimentsSeed pins the experiments namespace: it loads, is server-only, the seeded draft
// validates, and documents are accepted or refused by the schema and the namespace rule
// together — the two checks the API applies to every draft write (design/37 §4).
func TestExperimentsSeed(t *testing.T) {
	namespaces, err := seed.Load(seed.FS)
	if err != nil {
		t.Fatalf("Load(embedded): %v", err)
	}
	var ns *seed.Namespace
	for i := range namespaces {
		if namespaces[i].Name == experiment.Namespace {
			ns = &namespaces[i]
		}
	}
	if ns == nil {
		t.Fatalf("Load returned %v, no experiments", namespaceNames(namespaces))
	}
	// A salt is enough to compute every player's assignment, and an eligibility expression says
	// who is being tested; neither belongs in a client manifest.
	if ns.Audience != "server" {
		t.Errorf("audience = %q, want server", ns.Audience)
	}
	compiled, err := schema.Compile(ns.Schema)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	rules := nsrules.For(experiment.Namespace)
	if rules == nil {
		t.Fatal("experiments has no namespace rule")
	}
	check := func(doc string) (schemaIssues, ruleIssues []schema.Issue) {
		t.Helper()
		issues, err := schema.Validate(compiled, []byte(doc))
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		return issues, rules([]byte(doc))
	}

	if s, r := check(string(ns.Draft)); len(s)+len(r) > 0 {
		t.Fatalf("seeded draft: schema %v, rules %v", s, r)
	}

	mean := strings.Replace(goodExperiment,
		`{"metric": "day7_retention", "baseline": 0.12, "absolute": 0.02, "alpha": 0.05, "power": 0.9}`,
		`{"metric": "economy_spend", "baseline": 120, "standard_deviation": 300, "absolute": 15}`, 1)
	minimal := `{"id": "m", "salt": "minimal-salt", "variants": [{"id": "a", "weight": 1}, {"id": "b", "weight": 1}],
	  "starts_at": "2026-12-01T00:00:00Z", "ends_at": "2026-12-02T00:00:00Z", "metrics": ["sessions_per_player"],
	  "minimum_detectable_effect": {"metric": "sessions_per_player", "baseline": 4, "standard_deviation": 3, "absolute": 1}}`
	for name, doc := range map[string]string{
		"full proportion experiment": experimentsDoc(goodExperiment),
		"mean effect":                experimentsDoc(mean),
		"only the required members":  experimentsDoc(minimal),
	} {
		if s, r := check(doc); len(s)+len(r) > 0 {
			t.Errorf("%s refused: schema %v, rules %v", name, s, r)
		}
	}

	// Each case breaks one thing; want is where the refusal points.
	replace := func(old, new string) string {
		if !strings.Contains(goodExperiment, old) {
			t.Fatalf("test fixture lacks %q", old)
		}
		return experimentsDoc(strings.Replace(goodExperiment, old, new, 1))
	}
	long := strings.Repeat("x", experiment.MaxEligibilityLength+1)
	for _, c := range []struct {
		name, doc, want string
		byRule          bool
	}{
		// Refused by the schema.
		{"id with capitals", replace(`"store_layout"`, `"StoreLayout"`), "/experiments/0/id", false},
		{"short salt", replace(`"store-layout-2026-12"`, `"short"`), "/experiments/0/salt", false},
		{"one variant", replace(`,
    {"id": "grid", "weight": 4500, "description": "the grid layout"}`, ``), "/experiments/0/variants", false},
		{"weight above the buckets", replace(`"weight": 4500, "description": "today's store"`, `"weight": 10001`), "/experiments/0/variants/0/weight", false},
		{"fractional weight", replace(`"weight": 4500, "description": "today's store"`, `"weight": 45.5`), "/experiments/0/variants/0/weight", false},
		{"eligibility not a string", replace(`"player.platform == \"pc\""`, `{"cel": "true"}`), "/experiments/0/eligibility", false},
		{"eligibility too long", replace(`"player.platform == \"pc\""`, `"`+long+`"`), "/experiments/0/eligibility", false},
		{"not a timestamp", replace(`"2026-12-01T00:00:00Z"`, `"next tuesday"`), "/experiments/0/starts_at", false},
		{"unknown metric", replace(`"economy_spend", `, `"revenue", `), "/experiments/0/metrics/1", false},
		{"no metrics", replace(`["day7_retention", "economy_spend", "match_completion"]`, `[]`), "/experiments/0/metrics", false},
		{"repeated metric", replace(`"economy_spend", "match_completion"`, `"economy_spend", "economy_spend"`), "/experiments/0/metrics", false},
		{"no effect", replace(`"absolute": 0.02`, `"absolute": 0`), "/experiments/0/minimum_detectable_effect/absolute", false},
		{"alpha too loose", replace(`"alpha": 0.05`, `"alpha": 0.5`), "/experiments/0/minimum_detectable_effect/alpha", false},
		{"unknown member", replace(`"expected_players": 40000`, `"expected_players": 40000, "owner": "me"`), "/experiments/0", false},
		{"target is not a namespace", replace(`"ui.presentation:/store"`, `"UI Presentation"`), "/experiments/0/targets/0", false},
		{"target pointer without a slash", replace(`"ui.presentation:/store"`, `"ui.presentation:store"`), "/experiments/0/targets/0", false},
		{"target pointer with a bad escape", replace(`"ui.presentation:/store"`, `"ui.presentation:/a~2b"`), "/experiments/0/targets/0", false},
		// Refused by the namespace rule.
		{"ends before it starts", replace(`"2027-01-05T00:00:00+09:00"`, `"2026-11-01T00:00:00Z"`), "/experiments/0/ends_at", true},
		{"weights past the buckets", replace(`"weight": 4500, "description": "the grid layout"`, `"weight": 6000`), "/experiments/0/variants", true},
		{"too few players", replace(`"expected_players": 40000`, `"expected_players": 10000`), "/experiments/0/expected_players", true},
		{"gacha target", replace(`"economy.shop:/offers/3"`, `"economy.gacha:/pools/0"`), "/experiments/0/targets/1", true},
		{"loot target", replace(`"economy.shop:/offers/3"`, `"economy.rules:/classes"`), "/experiments/0/targets/1", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, r := check(c.doc)
			got := s
			if c.byRule {
				if len(s) > 0 {
					t.Fatalf("the schema refused what the rule should: %v", s)
				}
				got = r
			}
			if len(got) == 0 {
				t.Fatalf("accepted (schema %v, rules %v)", s, r)
			}
			found := false
			for _, is := range got {
				found = found || is.Pointer == c.want
			}
			if !found {
				t.Errorf("issues %v, none at %s", got, c.want)
			}
		})
	}
}

// TestExperimentsSchemaMetricsMatchTheList: the schema's two metric enums are exactly the
// metrics the experiment package defines, so a metric cannot be added to one and not the other.
func TestExperimentsSchemaMetricsMatchTheList(t *testing.T) {
	namespaces, err := seed.Load(seed.FS)
	if err != nil {
		t.Fatal(err)
	}
	var raw json.RawMessage
	for _, ns := range namespaces {
		if ns.Name == experiment.Namespace {
			raw = ns.Schema
		}
	}
	var s struct {
		Properties struct {
			Experiments struct {
				Items struct {
					Properties struct {
						Metrics struct {
							Items struct {
								Enum []string `json:"enum"`
							} `json:"items"`
						} `json:"metrics"`
						Effect struct {
							Properties struct {
								Metric struct {
									Enum []string `json:"enum"`
								} `json:"metric"`
							} `json:"properties"`
						} `json:"minimum_detectable_effect"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"experiments"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, m := range experiment.Metrics() {
		want = append(want, m.Name)
	}
	sort.Strings(want)
	p := s.Properties.Experiments.Items.Properties
	for name, got := range map[string][]string{"metrics": p.Metrics.Items.Enum, "minimum_detectable_effect.metric": p.Effect.Properties.Metric.Enum} {
		sorted := append([]string(nil), got...)
		sort.Strings(sorted)
		if !reflect.DeepEqual(sorted, want) {
			t.Errorf("%s enum = %v, want %v", name, got, want)
		}
	}
}
