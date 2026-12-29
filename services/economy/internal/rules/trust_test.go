package rules

import (
	"strings"
	"testing"
	"time"
)

const trustRules = `{
  "currencies": ["coin"],
  "items": [{"id": "essence", "stackable": true, "max_stack": 999}, {"id": "spell:1", "stackable": false}],
  "classes": {
    "mission.single": [{"item": "essence", "amount": 15}],
    "loot.essence": [{"item": "essence", "amount": 1}],
    "starter.kit": [{"item": "spell:1", "amount": 1}]
  }
}`

func loadTrust(t *testing.T, trust string) (*Set, error) {
	t.Helper()
	docs := map[string][]byte{NamespaceRules: []byte(trustRules)}
	if trust != "" {
		docs[NamespaceTrust] = []byte(trust)
	}
	return Load(docs, "1", "test")
}

// A set without the document is the pre-R0 economy: nothing configured, observe, nothing checked.
func TestTrustDefaultIsUnconfiguredObserve(t *testing.T) {
	set, err := loadTrust(t, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tr := set.Trust()
	if tr == nil || tr.Configured() || tr.Enforce() || tr.Mode() != TrustModeObserve {
		t.Fatalf("default trust = configured %v enforce %v mode %q, want unconfigured observe", tr.Configured(), tr.Enforce(), tr.Mode())
	}
	var nilSet *Set
	if nilSet.Trust().Configured() {
		t.Error("a nil set must answer an unconfigured trust")
	}
	if len(tr.Budgets("dedicated")) != 0 || tr.MaxClasses() != 0 || tr.UnitCap("item:essence") != 0 {
		t.Error("an unconfigured trust must carry no limits")
	}
}

func TestTrustLoadsAndAnswers(t *testing.T) {
	set, err := loadTrust(t, `{
	  "mode": "enforce",
	  "classes": {
	    "mission.single": {"max_per_match": 1},
	    "loot.essence": {"max_per_match": 150},
	    "starter.kit": {"grant_route": true}
	  },
	  "match": {"max_classes": 4, "max_units": {"item:essence": 170}},
	  "budgets": [
	    {"tier": "dedicated", "unit": "item:essence", "amount": 400, "window": "24h"},
	    {"unit": "matches", "amount": 12, "window": "24h"},
	    {"tier": "*", "unit": "item:essence", "amount": 900, "window": "168h"}
	  ]
	}`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tr := set.Trust()
	if !tr.Configured() || !tr.Enforce() || tr.Mode() != "enforce" {
		t.Fatalf("mode = %q enforce=%v", tr.Mode(), tr.Enforce())
	}
	if c, ok := tr.Class("loot.essence"); !ok || c.MaxPerMatch != 150 || c.GrantRoute {
		t.Errorf("loot.essence = %+v %v", c, ok)
	}
	if c, ok := tr.Class("starter.kit"); !ok || !c.GrantRoute || c.MaxPerMatch != 0 {
		t.Errorf("starter.kit = %+v %v", c, ok)
	}
	if _, ok := tr.Class("unknown"); ok {
		t.Error("an unmentioned class must not be found")
	}
	if tr.MaxClasses() != 4 || tr.UnitCap("item:essence") != 170 {
		t.Errorf("match limits = %d %d", tr.MaxClasses(), tr.UnitCap("item:essence"))
	}
	b := tr.Budgets("dedicated")
	if len(b) != 3 {
		t.Fatalf("budgets for dedicated = %d, want 3 (two own, one wildcard)", len(b))
	}
	if got := tr.Budgets("p2p_host"); len(got) != 1 || got[0].Tier != "*" || got[0].Window != 168*time.Hour {
		t.Errorf("budgets for another tier = %+v, want only the wildcard", got)
	}
	if !tr.BudgetUnits()["matches"] || !tr.BudgetUnits()["item:essence"] {
		t.Errorf("budget units = %v", tr.BudgetUnits())
	}
}

func TestTrustModeDefaultsToObserve(t *testing.T) {
	set, err := loadTrust(t, `{"classes": {"loot.essence": {"max_per_match": 5}}}`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if set.Trust().Enforce() || set.Trust().Mode() != TrustModeObserve || !set.Trust().Configured() {
		t.Errorf("a document that omits mode must observe, got %q", set.Trust().Mode())
	}
}

func TestTrustRefusals(t *testing.T) {
	cases := []struct {
		name, doc, want string
	}{
		{"unknown field", `{"mode":"observe","hold":"1h"}`, "unknown field"},
		{"bad mode", `{"mode":"strict"}`, "must be"},
		{"undeclared class", `{"classes":{"nope":{"max_per_match":1}}}`, "not a declared reward class"},
		{"negative max_per_match", `{"classes":{"loot.essence":{"max_per_match":-1}}}`, "must not be negative"},
		{"negative max_classes", `{"match":{"max_classes":-2}}`, "must not be negative"},
		{"undeclared item unit", `{"match":{"max_units":{"item:ghost":5}}}`, "do not declare"},
		{"matches as a unit cap", `{"match":{"max_units":{"matches":5}}}`, "only for budgets"},
		{"non-positive unit cap", `{"match":{"max_units":{"item:essence":0}}}`, "must be positive"},
		{"unknown unit kind", `{"budgets":[{"unit":"gold","amount":1,"window":"1h"}]}`, "item:<id> or currency:<id>"},
		{"undeclared currency", `{"budgets":[{"unit":"currency:gem","amount":1,"window":"1h"}]}`, "do not declare"},
		{"zero amount", `{"budgets":[{"unit":"matches","amount":0,"window":"1h"}]}`, "must be positive"},
		{"missing window", `{"budgets":[{"unit":"matches","amount":1}]}`, "window"},
		{"window too long", `{"budgets":[{"unit":"matches","amount":1,"window":"9999h"}]}`, "window"},
		{"bad tier", `{"budgets":[{"tier":"lan_party","unit":"matches","amount":1,"window":"1h"}]}`, "tier"},
		{"duplicate budget", `{"budgets":[{"unit":"matches","amount":1,"window":"1h"},{"tier":"dedicated","unit":"matches","amount":2,"window":"1h"}]}`, "declared twice"},
		{"trailing data", `{"mode":"observe"} {}`, "trailing"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := loadTrust(t, c.doc)
			if err == nil {
				t.Fatalf("Load accepted %s", c.doc)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

// A refused trust document refuses the release: the service keeps the last good set, which is how
// every other document behaves.
func TestTrustFailureIsAllOrNothing(t *testing.T) {
	set, err := loadTrust(t, `{"mode":"enforce","classes":{"nope":{}}}`)
	if err == nil || set != nil {
		t.Fatalf("Load = %v, %v; want a refusal and no set", set, err)
	}
}
