package rules

import (
	"strings"
	"testing"
	"time"
)

// guardedKinds is a document that uses every guard once.
const guardedKinds = `{
  "daily.box":  {"max_open": 3, "classes": ["match.default"], "mint_limit": {"count": 1, "window": "24h"}, "delay": {"min": "1h", "max": "48h"}},
  "event.mail": {}
}`

func TestEntitlementGuardsLoad(t *testing.T) {
	r, err := LoadEnvWithEntitlements(goodCurrencies, "", goodClasses, "", guardedKinds)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	k, _ := r.EntitlementKind("daily.box")
	if len(k.Classes) != 1 || k.Classes[0] != "match.default" {
		t.Errorf("Classes = %v", k.Classes)
	}
	if k.MintLimit == nil || k.MintLimit.Count != 1 || k.MintLimit.Window != 24*time.Hour {
		t.Errorf("MintLimit = %+v", k.MintLimit)
	}
	if k.Delay == nil || *k.Delay.Min != time.Hour || *k.Delay.Max != 48*time.Hour {
		t.Errorf("Delay = %+v", k.Delay)
	}
	if !k.AllowsClass("match.default") || k.AllowsClass("shop.refund") {
		t.Error("AllowsClass does not follow the list")
	}
	if !k.Delay.Allows(time.Hour) || !k.Delay.Allows(48*time.Hour) || k.Delay.Allows(time.Hour-1) || k.Delay.Allows(48*time.Hour+1) {
		t.Error("Delay.Allows does not treat both bounds as inclusive")
	}
}

// A kind with none of the guards is exactly what it was before they existed.
func TestEntitlementKindWithoutGuardsIsUnchanged(t *testing.T) {
	r, err := LoadEnvWithEntitlements(goodCurrencies, "", goodClasses, "", guardedKinds)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := r.EntitlementKind("event.mail")
	if k.Classes != nil || k.MintLimit != nil || k.Delay != nil || k.MaxOpen != 0 {
		t.Errorf("an unguarded kind carries guards: %+v", k)
	}
	if !k.AllowsClass("anything") {
		t.Error("an unguarded kind must allow any class")
	}
}

func TestEntitlementDelayWithOneBoundIsOpenOnTheOtherSide(t *testing.T) {
	r, err := LoadEnvWithEntitlements(goodCurrencies, "", goodClasses, "",
		`{"later":{"delay":{"min":"0s"}},"soon":{"delay":{"max":"10m"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	later, _ := r.EntitlementKind("later")
	soon, _ := r.EntitlementKind("soon")
	if later.Delay.Allows(-time.Second) || !later.Delay.Allows(1000*time.Hour) {
		t.Error("min only: the past must be refused and the far future allowed")
	}
	if !soon.Delay.Allows(-time.Hour) || soon.Delay.Allows(11*time.Minute) {
		t.Error("max only: the past must be allowed and beyond the max refused")
	}
}

func TestLoadRefusesBadEntitlementGuards(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"empty classes":                 {`{"k":{"classes":[]}}`, "empty classes list"},
		"undeclared class":              {`{"k":{"classes":["no.such"]}}`, "not a declared reward class"},
		"duplicate class":               {`{"k":{"classes":["match.default","match.default"]}}`, "twice"},
		"zero mint count":               {`{"k":{"mint_limit":{"count":0,"window":"24h"}}}`, "count 0"},
		"negative mint count":           {`{"k":{"mint_limit":{"count":-1,"window":"24h"}}}`, "count -1"},
		"no mint window":                {`{"k":{"mint_limit":{"count":1}}}`, "no positive window"},
		"zero mint window":              {`{"k":{"mint_limit":{"count":1,"window":"0s"}}}`, "no positive window"},
		"mint window not a Go duration": {`{"k":{"mint_limit":{"count":1,"window":"1 day"}}}`, "Go duration"},
		"mint window a number":          {`{"k":{"mint_limit":{"count":1,"window":86400}}}`, "duration must be a string"},
		"unknown mint member":           {`{"k":{"mint_limit":{"count":1,"window":"1h","per":"x"}}}`, "unknown field"},
		"empty delay":                   {`{"k":{"delay":{}}}`, "empty delay"},
		"negative delay min":            {`{"k":{"delay":{"min":"-1h"}}}`, "must not be negative"},
		"zero delay max":                {`{"k":{"delay":{"max":"0s"}}}`, "must be positive"},
		"min above max":                 {`{"k":{"delay":{"min":"2h","max":"1h"}}}`, "above max"},
		"unknown guard":                 {`{"k":{"cooldown":"1h"}}`, "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadEnvWithEntitlements(goodCurrencies, "", goodClasses, "", tc.doc)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestEarlyClaimLoads(t *testing.T) {
	r, err := LoadEnvWithEntitlements(goodCurrencies, "", goodClasses, "",
		`{"a":{"early_claim":{"cost":[{"currency":"gem","amount":2},{"currency":"coin","amount":5}],"per":"30m"}},"b":{"early_claim":{"cost":[{"currency":"coin","amount":1}]}},"c":{}}`)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := r.EntitlementKind("a")
	if a.EarlyClaim == nil || a.EarlyClaim.Per != 30*time.Minute || len(a.EarlyClaim.Cost) != 2 {
		t.Fatalf("a = %+v", a.EarlyClaim)
	}
	if b, _ := r.EntitlementKind("b"); b.EarlyClaim == nil || b.EarlyClaim.Per != 0 {
		t.Errorf("b must charge once: %+v", b.EarlyClaim)
	}
	if c, _ := r.EntitlementKind("c"); c.EarlyClaim != nil {
		t.Error("an absent early_claim must stay nil")
	}
}

func TestLoadRefusesBadEarlyClaim(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"no cost":          {`{"k":{"early_claim":{}}}`, "no cost"},
		"empty cost":       {`{"k":{"early_claim":{"cost":[]}}}`, "no cost"},
		"unknown currency": {`{"k":{"early_claim":{"cost":[{"currency":"nope","amount":1}]}}}`, "not a declared currency"},
		"zero amount":      {`{"k":{"early_claim":{"cost":[{"currency":"coin","amount":0}]}}}`, "must be positive"},
		"duplicate":        {`{"k":{"early_claim":{"cost":[{"currency":"coin","amount":1},{"currency":"coin","amount":2}]}}}`, "twice"},
		"per too fine":     {`{"k":{"early_claim":{"cost":[{"currency":"coin","amount":1}],"per":"1ms"}}}`, "at least"},
		"per a number":     {`{"k":{"early_claim":{"cost":[{"currency":"coin","amount":1}],"per":60}}}`, "duration must be a string"},
		"item as cost":     {`{"k":{"early_claim":{"cost":[{"item":"x","amount":1}]}}}`, "unknown field"},
		"unknown member":   {`{"k":{"early_claim":{"cost":[{"currency":"coin","amount":1}],"free":true}}}`, "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadEnvWithEntitlements(goodCurrencies, "", goodClasses, "", tc.doc)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
