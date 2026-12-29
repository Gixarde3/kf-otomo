package experiment

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// validExperiment is one definition that keeps every rule; the cases below each break one.
const validExperiment = `{
  "id": "onboarding_tips",
  "salt": "onboarding-tips-2026-11",
  "variants": [{"id": "control", "weight": 5000}, {"id": "tips", "weight": 5000}],
  "eligibility": "player.days_since_signup < 1",
  "starts_at": "2026-12-01T00:00:00Z",
  "ends_at": "2026-12-29T00:00:00Z",
  "metrics": ["day1_retention", "sessions_per_player"],
  "minimum_detectable_effect": {"metric": "day1_retention", "baseline": 0.30, "absolute": 0.05},
  "expected_players": 2748,
  "targets": ["ui.presentation", "economy.rules:/currencies", "economy.shop"]
}`

// with returns validExperiment with members replaced (a nil value deletes one).
func with(t *testing.T, changes map[string]any) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(validExperiment), &m); err != nil {
		t.Fatal(err)
	}
	for k, v := range changes {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func doc(experiments ...string) []byte {
	return []byte(`{"experiments":[` + strings.Join(experiments, ",") + `]}`)
}

func pointers(problems []Problem) []string {
	var out []string
	for _, p := range problems {
		out = append(out, p.Pointer)
	}
	return out
}

func TestValidateValid(t *testing.T) {
	if p := Validate(doc(validExperiment)); p != nil {
		t.Fatalf("valid experiment refused: %+v", p)
	}
	if p := Validate(doc()); p != nil {
		t.Fatalf("empty document refused: %+v", p)
	}
	second := with(t, map[string]any{"id": "second", "salt": "another-salt-1"})
	if p := Validate(doc(validExperiment, second)); p != nil {
		t.Fatalf("two experiments refused: %+v", p)
	}
}

func TestValidateRules(t *testing.T) {
	mde := func(m map[string]any) map[string]any {
		base := map[string]any{"metric": "day1_retention", "baseline": 0.30, "absolute": 0.05}
		for k, v := range m {
			if v == nil {
				delete(base, k)
			} else {
				base[k] = v
			}
		}
		return base
	}
	tests := []struct {
		name string
		doc  []byte
		want []string
	}{
		{"duplicate id", doc(validExperiment, with(t, map[string]any{"salt": "different-salt"})), []string{"/experiments/1/id"}},
		{"duplicate salt", doc(validExperiment, with(t, map[string]any{"id": "other"})), []string{"/experiments/1/salt"}},
		{"duplicate variant id", doc(with(t, map[string]any{"variants": []any{
			map[string]any{"id": "a", "weight": 10}, map[string]any{"id": "a", "weight": 10}}, "expected_players": nil})),
			[]string{"/experiments/0/variants/1/id"}},
		{"weights add to zero", doc(with(t, map[string]any{"variants": []any{
			map[string]any{"id": "a", "weight": 0}, map[string]any{"id": "b", "weight": 0}}})),
			[]string{"/experiments/0/variants"}},
		{"weights above the buckets", doc(with(t, map[string]any{"variants": []any{
			map[string]any{"id": "a", "weight": 6000}, map[string]any{"id": "b", "weight": 6000}}})),
			[]string{"/experiments/0/variants"}},
		{"ends before it starts", doc(with(t, map[string]any{"ends_at": "2026-11-30T00:00:00Z"})), []string{"/experiments/0/ends_at"}},
		{"ends as it starts", doc(with(t, map[string]any{"ends_at": "2026-12-01T09:00:00+09:00"})), []string{"/experiments/0/ends_at"}},
		{"effect on a metric not judged", doc(with(t, map[string]any{"metrics": []any{"sessions_per_player"}})), []string{"/experiments/0/minimum_detectable_effect/metric"}},
		{"rate baseline above 1", doc(with(t, map[string]any{"minimum_detectable_effect": mde(map[string]any{"baseline": 1.2})})), []string{"/experiments/0/minimum_detectable_effect/baseline"}},
		{"rate rises past 1", doc(with(t, map[string]any{"minimum_detectable_effect": mde(map[string]any{"baseline": 0.97})})), []string{"/experiments/0/minimum_detectable_effect/absolute"}},
		{"rate with a standard deviation", doc(with(t, map[string]any{"minimum_detectable_effect": mde(map[string]any{"standard_deviation": 0.4})})), []string{"/experiments/0/minimum_detectable_effect/standard_deviation"}},
		{"mean without a standard deviation", doc(with(t, map[string]any{"minimum_detectable_effect": mde(map[string]any{"metric": "sessions_per_player", "baseline": 3})})), []string{"/experiments/0/minimum_detectable_effect/standard_deviation"}},
		// 2748 players at 50/50 give 1374 a variant, exactly what 30% → 35% needs; one fewer
		// does not.
		{"one player short of the effect", doc(with(t, map[string]any{"expected_players": 2747})), []string{"/experiments/0/expected_players"}},
		{"uneven split decided by the smaller variant", doc(with(t, map[string]any{"variants": []any{
			map[string]any{"id": "control", "weight": 8000}, map[string]any{"id": "tips", "weight": 2000}}, "expected_players": 5000})),
			[]string{"/experiments/0/expected_players"}},
		{"a holdout counts against the variants", doc(with(t, map[string]any{"variants": []any{
			map[string]any{"id": "control", "weight": 1000}, map[string]any{"id": "tips", "weight": 1000}}})),
			[]string{"/experiments/0/expected_players"}},
		{"mean effect out of reach", doc(with(t, map[string]any{"minimum_detectable_effect": map[string]any{
			"metric": "sessions_per_player", "baseline": 3, "standard_deviation": 2, "absolute": 0.1}})),
			[]string{"/experiments/0/expected_players"}},
		{"gacha target", doc(with(t, map[string]any{"targets": []any{"ui.motd", "economy.gacha"}})), []string{"/experiments/0/targets/1"}},
		{"gacha pointer target", doc(with(t, map[string]any{"targets": []any{"economy.gacha:/pools/0/entries"}})), []string{"/experiments/0/targets/0"}},
		{"loot classes target", doc(with(t, map[string]any{"targets": []any{"economy.rules:/classes/loot.small"}})), []string{"/experiments/0/targets/0"}},
		{"whole economy rules target", doc(with(t, map[string]any{"targets": []any{"economy.rules"}})), []string{"/experiments/0/targets/0"}},
		{"trust target", doc(with(t, map[string]any{"targets": []any{"economy.trust:/p2p_host/facts"}})), []string{"/experiments/0/targets/0"}},
		{"several problems, document order", doc(with(t, map[string]any{"ends_at": "2026-01-01T00:00:00Z", "targets": []any{"economy.gacha"}})),
			[]string{"/experiments/0/targets/0", "/experiments/0/ends_at"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Validate(tt.doc)
			if !reflect.DeepEqual(pointers(got), tt.want) {
				t.Fatalf("pointers = %v, want %v (%+v)", pointers(got), tt.want, got)
			}
			for _, p := range got {
				if p.Message == "" {
					t.Errorf("%s: empty message", p.Pointer)
				}
			}
		})
	}
}

func TestValidateExplainsTheShortfall(t *testing.T) {
	got := Validate(doc(with(t, map[string]any{"expected_players": 2000})))
	if len(got) != 1 {
		t.Fatalf("problems = %+v", got)
	}
	for _, want := range []string{"needs 1374 players in every variant", "only 1000", "smallest detectable effect with that many is 0.0"} {
		if !strings.Contains(got[0].Message, want) {
			t.Errorf("message %q lacks %q", got[0].Message, want)
		}
	}
}

func TestValidateWithoutExpectedPlayersChecksNoSampleSize(t *testing.T) {
	// A tiny effect is allowed when nobody claims how many players will come.
	d := with(t, map[string]any{"expected_players": nil, "minimum_detectable_effect": map[string]any{"metric": "day1_retention", "baseline": 0.3, "absolute": 0.0001}})
	if p := Validate(doc(d)); p != nil {
		t.Fatalf("refused: %+v", p)
	}
}

// A draft need not satisfy the schema; shape problems are the schema's to report.
func TestValidateToleratesShapeErrors(t *testing.T) {
	for _, d := range []string{
		`{`, `[]`, `{"experiments":{}}`, `{"experiments":[1,"x",null]}`,
		`{"experiments":[{"id":5,"variants":"no","starts_at":"soon","ends_at":"later"}]}`,
		`{"experiments":[{"variants":[{"id":"a","weight":"half"},{"id":"b","weight":-3}]}]}`,
		`{"experiments":[{"minimum_detectable_effect":{"metric":"unknown","baseline":0.3,"absolute":0.1}}]}`,
		`{"experiments":[{"minimum_detectable_effect":"big","targets":[3,null]}]}`,
		`{"experiments":[{"expected_players":"many","minimum_detectable_effect":{"metric":"day1_retention","baseline":0.3,"absolute":0.01}}]}`,
	} {
		if p := Validate([]byte(d)); p != nil {
			t.Errorf("%s: %+v", d, p)
		}
	}
}

func TestForbiddenTarget(t *testing.T) {
	for _, c := range []struct {
		target string
		bad    bool
	}{
		{"economy.gacha", true},
		{"economy.gacha:/pools", true},
		{"economy.gacha.extra", true},
		{"economy.trust", true},
		{"economy.trust:/budgets", true},
		{"economy.rules", true},
		{"economy.rules:/classes", true},
		{"economy.rules:/classes/match.win", true},
		{"economy.rules:/currencies", false},
		{"economy.rules:/classes~1x", false}, // the member "classes/x", not under /classes
		{"economy.rules:/classesx", false},
		{"economy.shop", false},
		{"economy.tasks", false},
		{"economy", false},
		{"economy.gachapon", false},
		{"session.loadout", false},
	} {
		if _, bad := ForbiddenTarget(c.target); bad != c.bad {
			t.Errorf("ForbiddenTarget(%q) = %v, want %v", c.target, bad, c.bad)
		}
	}
}

func TestMetrics(t *testing.T) {
	seen := map[string]bool{}
	for _, m := range Metrics() {
		if seen[m.Name] || m.Definition == "" || (m.Kind != Proportion && m.Kind != Mean) {
			t.Errorf("bad metric %+v", m)
		}
		seen[m.Name] = true
		if got, ok := LookupMetric(m.Name); !ok || got.Name != m.Name {
			t.Errorf("LookupMetric(%q) = %v, %v", m.Name, got, ok)
		}
	}
	if _, ok := LookupMetric("revenue"); ok {
		t.Error("unknown metric found")
	}
}
