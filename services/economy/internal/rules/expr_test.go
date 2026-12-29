package rules

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func matchValues(t *testing.T, set *Set, fields string) Values {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(fields), &raw); err != nil {
		t.Fatal(err)
	}
	v, err := set.ValidateFact("match.ended", raw)
	if err != nil {
		t.Fatalf("ValidateFact: %v", err)
	}
	return v
}

const baseMatch = `{"won": true, "mode": "flag", "score": 1200, "duration_s": 300, "ratio": 1.5, "at": "2026-11-20T10:00:00Z"}`

// TestExprConditionAndFormula: an expression condition gates a track and a formula measures it,
// over the fact's typed fields, the player and the evaluation time.
func TestExprConditionAndFormula(t *testing.T) {
	set, err := loadFactsTasks(t, `
	  {"id": "big.wins", "on": "match.ended",
	   "when": {"expr": "fact.won && fact.score > 1000 && fact.mode in ['flag', 'duel']"},
	   "measure": {"expr": "fact.score / 100 + (fact.ratio > 1.0 ? 5 : 0)"},
	   "term": {"kind": "lifetime"}, "steps": [{"target": 10, "class": "mission.small"}]},
	  {"id": "night", "on": "match.ended",
	   "when": {"all": [{"field": "won", "eq": true}, {"expr": "now.getHours('UTC') < 6 && player.id != ''"}]},
	   "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	big, _ := set.Track("big.wins")
	night, _ := set.Track("night")
	if !big.When.Expr.Compiled() || big.Measure.Kind() != "expr" || big.When.Expr.Cost() == 0 {
		t.Fatalf("big.wins was not compiled: when %+v measure %+v", big.When, big.Measure)
	}

	at := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	v := matchValues(t, set, baseMatch).WithContext("p-1", at)
	if !big.When.Match(v) {
		t.Error("big.wins when = false for a won flag match scoring 1200")
	}
	n, err := big.Measure.Contribution(v)
	if err != nil || n != 17 {
		t.Errorf("contribution = %d, %v; want 12 + 5 = 17", n, err)
	}
	if !night.When.Match(v) {
		t.Error("night when = false at 03:00 UTC")
	}
	if night.When.Match(matchValues(t, set, baseMatch).WithContext("p-1", at.Add(5*time.Hour))) {
		t.Error("night when = true at 08:00 UTC")
	}
	lost := matchValues(t, set, `{"won": false, "mode": "flag", "score": 5000, "duration_s": 1, "ratio": 0.1, "at": "2026-11-20T10:00:00Z"}`)
	if big.When.Match(lost.WithContext("p", at)) {
		t.Error("big.wins counted a loss")
	}
}

// TestExprRefusedAtLoad: every way an expression can be wrong is a refused document whose message
// says where and why.
func TestExprRefusedAtLoad(t *testing.T) {
	cases := []struct {
		name, track, want string
	}{
		{"syntax", `"when": {"expr": "fact.won &&"}`, `does not compile`},
		{"unknown field", `"when": {"expr": "fact.kills > 1"}`, `fact "match.ended" offers`},
		{"wrong type", `"when": {"expr": "fact.mode > 1"}`, `does not compile`},
		{"not a bool", `"when": {"expr": "fact.score"}`, `it must answer bool`},
		{"formula not an int", `"measure": {"expr": "fact.ratio * 2.0"}`, `it must answer int`},
		{"empty", `"when": {"expr": " "}`, `expr is empty`},
		{"too long", `"when": {"expr": "` + strings.Repeat("fact.won && ", 100) + `true"}`, `bytes; at most`},
		{"too costly", `"when": {"expr": "[1,2,3,4,5,6,7,8,9,10].all(a, [1,2,3,4,5,6,7,8,9,10].all(b, [1,2,3,4,5,6,7,8,9,10].all(c, [1,2,3,4,5,6,7,8,9,10].all(d, a+b+c+d >= 0))))"}`, `the budget is`},
		{"expr with another member", `"when": {"expr": "true", "field": "won"}`, `carries another member`},
		{"two measures", `"measure": {"expr": "1", "count": 1}`, `exactly one of count, sum, max, streak, expr`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadFactsTasks(t, `{"id": "x", "on": "match.ended", `+tc.track+`,
			  "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`)
			if err == nil {
				t.Fatal("Load accepted the document")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v\nwant it to contain %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), "track \"x\"") && tc.name != "expr with another member" {
				t.Errorf("error does not name the track: %v", err)
			}
		})
	}
}

// TestExprRuntimeFailures: a condition that fails at runtime answers false; a formula that fails
// is a refusal, never a silent zero.
func TestExprRuntimeFailures(t *testing.T) {
	set, err := loadFactsTasks(t, `
	  {"id": "div", "on": "match.ended", "when": {"expr": "100 / (fact.score - 1200) > 0"},
	   "measure": {"expr": "100 / (fact.score - 1200)"},
	   "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tr, _ := set.Track("div")
	v := matchValues(t, set, baseMatch).WithContext("p", time.Now())
	if tr.When.Match(v) {
		t.Error("a condition dividing by zero matched")
	}
	if _, err := tr.Measure.Contribution(v); !errors.Is(err, ErrInvalidFactField) || !errors.Is(err, ErrExprEval) {
		t.Errorf("contribution error = %v, want ErrInvalidFactField wrapping ErrExprEval", err)
	}
}

// TestExprInTriggers: entitlement trigger conditions take expressions too, compiled against the
// fact the trigger listens to.
func TestExprInTriggers(t *testing.T) {
	rulesDoc := `{
	  "currencies": ["coin"],
	  "classes": {"crate.small": [{"currency": "coin", "amount": 1}], "crate.big": [{"currency": "coin", "amount": 5}]},
	  "entitlements": {"crate": {}},
	  "entitlement_triggers": [{"on": "match.ended", "kind": "crate",
	    "when": {"expr": "fact.won"},
	    "pick": [{"when": {"expr": "fact.score >= 1000"}, "class": "crate.big"}, {"class": "crate.small"}]}]
	}`
	set, err := Load(map[string][]byte{
		NamespaceRules: []byte(rulesDoc),
		NamespaceTasks: []byte(`{` + factDeclarations + `, "tracks": []}`),
	}, "", "test")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	trg := set.TriggersForFact("match.ended")[0]
	v := matchValues(t, set, baseMatch).WithContext("p", time.Now())
	pick, ok := trg.Choose(v)
	if !trg.Matches(v) || !ok || pick.Class != "crate.big" {
		t.Errorf("pick = %+v %v, want crate.big", pick, ok)
	}

	bad := strings.Replace(rulesDoc, `fact.score >= 1000`, `fact.nope`, 1)
	_, err = Load(map[string][]byte{
		NamespaceRules: []byte(bad),
		NamespaceTasks: []byte(`{` + factDeclarations + `, "tracks": []}`),
	}, "", "test")
	if err == nil || !strings.Contains(err.Error(), "entitlement_triggers[0].pick[0].when.expr") {
		t.Errorf("error = %v, want one naming entitlement_triggers[0].pick[0].when.expr", err)
	}
}

// TestExprFieldNamesThatAreNotIdentifiers: a field CEL cannot name is left out of the environment
// rather than breaking it, and the grammar still reaches it.
func TestExprFieldNamesThatAreNotIdentifiers(t *testing.T) {
	_, err := Load(map[string][]byte{
		NamespaceRules: []byte(factRulesDoc),
		NamespaceTasks: []byte(`{"facts": {"odd": {"fields": {"a-b": "integer", "stats.kills": "integer", "in": "integer"}}},
		  "tracks": [{"id": "t", "on": "odd", "when": {"all": [{"expr": "fact.stats.kills > 1"}, {"field": "a-b", "gt": 0}]},
		    "term": {"kind": "lifetime"}, "steps": [{"target": 1, "class": "mission.small"}]}]}`),
	}, "", "test")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
}
