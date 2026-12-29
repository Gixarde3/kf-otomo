package rules

import (
	"strings"
	"testing"
	"time"
)

const (
	goodCurrencies = "coin, gem"
	goodClasses    = `{"match.default":[{"currency":"coin","amount":100}],"shop.refund":[{"currency":"coin","amount":50},{"currency":"gem","amount":1}]}`
	goodCeilings   = `[{"faucet":"match.default","currency":"coin","amount":250,"window":"24h"},{"faucet":"*","currency":"gem","amount":5,"window":"1h"}]`
	// Two kinds: one capped, one declared without a cap, which is the "no ceiling if absent" case.
	goodEntitlements = `{"daily.box":{"max_open":3,"description":"one a day"},"event.mail":{}}`
)

func TestLoadAcceptsAValidSet(t *testing.T) {
	r, err := LoadEnv(goodCurrencies, "", goodClasses, goodCeilings)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := r.Currencies(); len(got) != 2 || got[0] != "coin" || got[1] != "gem" {
		t.Errorf("Currencies() = %v, want [coin gem] sorted", got)
	}
	if !r.Known("coin") || r.Known("gold") {
		t.Error("Known() does not match the configured currencies")
	}

	class, ok := r.Class("shop.refund")
	if !ok {
		t.Fatal("Class(shop.refund) not found")
	}
	if len(class.Grants) != 2 || class.Grants[0].Currency != "coin" || class.Grants[1].Currency != "gem" {
		t.Errorf("grants = %+v, want coin then gem in currency order", class.Grants)
	}
	if _, ok := r.Class("no.such.class"); ok {
		t.Error("Class() found a class that is not configured")
	}
}

// TestCeilingPrecedence: a class's own ceiling wins over the wildcard, and the wildcard still
// applies where no specific one exists.
func TestCeilingPrecedence(t *testing.T) {
	r, err := LoadEnv(goodCurrencies, "", goodClasses, goodCeilings)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c, ok := r.CeilingFor("match.default", "coin"); !ok || c.Amount != 250 || c.Window != 24*time.Hour {
		t.Errorf("match.default/coin ceiling = %+v (%v), want 250 per 24h", c, ok)
	}
	if c, ok := r.CeilingFor("shop.refund", "gem"); !ok || c.Amount != 5 || c.Window != time.Hour {
		t.Errorf("shop.refund/gem ceiling = %+v (%v), want the wildcard 5 per 1h", c, ok)
	}
	if _, ok := r.CeilingFor("shop.refund", "coin"); ok {
		t.Error("a ceiling was found where none is configured")
	}
}

// TestLoadRefusesBadRules: every one of these is a container that refuses to start, which is the
// point — a class that pays nothing is worse than a service that will not run.
func TestLoadRefusesBadRules(t *testing.T) {
	cases := []struct {
		name                string
		currencies, classes string
		ceilings            string
		wantInMessage       string
	}{
		{"no currencies", "", goodClasses, "", "no currencies"},
		{"bad currency", "Coin!", goodClasses, "", "not 1-64 characters"},
		{"no classes", goodCurrencies, "", "", "no reward classes"},
		{"class grants nothing", goodCurrencies, `{"match.default":[]}`, "", "grants nothing"},
		{"unknown currency", goodCurrencies, `{"match.default":[{"currency":"gold","amount":1}]}`, "", "unknown currency"},
		{"zero amount", goodCurrencies, `{"match.default":[{"currency":"coin","amount":0}]}`, "", "must be positive"},
		{"negative amount", goodCurrencies, `{"match.default":[{"currency":"coin","amount":-5}]}`, "", "must be positive"},
		{"currency twice", goodCurrencies, `{"match.default":[{"currency":"coin","amount":1},{"currency":"coin","amount":2}]}`, "", "twice"},
		{"malformed classes", goodCurrencies, `{not json`, "", "classes:"},
		{"ceiling for an unknown faucet", goodCurrencies, goodClasses, `[{"faucet":"no.such.class","currency":"coin","amount":1,"window":"1h"}]`, "not a configured reward class"},
		{"ceiling window", goodCurrencies, goodClasses, `[{"faucet":"*","currency":"coin","amount":1,"window":"soon"}]`, "positive Go duration"},
		{"ceiling amount", goodCurrencies, goodClasses, `[{"faucet":"*","currency":"coin","amount":0,"window":"1h"}]`, "must be positive"},
		{"ceiling twice", goodCurrencies, goodClasses, `[{"faucet":"*","currency":"coin","amount":1,"window":"1h"},{"faucet":"*","currency":"coin","amount":2,"window":"1h"}]`, "twice"},
	}
	for _, tc := range cases {
		_, err := LoadEnv(tc.currencies, "", tc.classes, tc.ceilings)
		if err == nil {
			t.Errorf("%s: Load accepted the set", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantInMessage) {
			t.Errorf("%s: error %q does not mention %q", tc.name, err, tc.wantInMessage)
		}
	}
}

// TestLoadReportsEveryProblemAtOnce: one start-up should tell an operator everything that is
// wrong, not one variable per deploy. Each value here fails a different check, and none of them
// pre-empts another.
func TestLoadReportsEveryProblemAtOnce(t *testing.T) {
	_, err := LoadEnvWithEntitlements("coin", "",
		`{"x":[{"currency":"coin","amount":0},{"currency":"gold","amount":1}]}`,
		`[{"faucet":"*","currency":"coin","amount":1,"window":"soon"},{"faucet":"nope","currency":"coin","amount":1,"window":"1h"}]`,
		`{"daily.box":{"max_open":0}}`)
	if err == nil {
		t.Fatal("Load accepted an entirely broken set")
	}
	for _, want := range []string{"must be positive", "unknown currency", "positive Go duration", "not a configured reward class", "max_open 0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// TestClassReturnsACopy: a caller cannot mutate the rule set through a returned class.
func TestClassReturnsACopy(t *testing.T) {
	r, err := LoadEnv(goodCurrencies, "", goodClasses, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	class, _ := r.Class("match.default")
	class.Grants[0].Amount = 1_000_000
	again, _ := r.Class("match.default")
	if again.Grants[0].Amount != 100 {
		t.Errorf("the rule set was mutated through a returned class: %+v", again.Grants)
	}
}

// TestEntitlementKindsAreDeclarations: a kind is a declaration with a cap, and a kind that is
// absent is absent — the lookup is what a create consults before it writes anything, so its
// second result is the closed-by-default rule in one place.
func TestEntitlementKindsAreDeclarations(t *testing.T) {
	r, err := LoadEnvWithEntitlements(goodCurrencies, "", goodClasses, goodCeilings, goodEntitlements)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	kind, ok := r.EntitlementKind("daily.box")
	if !ok {
		t.Fatal("EntitlementKind(daily.box) not found")
	}
	if kind.MaxOpen != 3 || kind.Description != "one a day" {
		t.Errorf("daily.box = %+v, want max_open 3 and its description", kind)
	}

	// Declared without max_open: legal, and it means no cap rather than a cap of zero.
	if kind, ok := r.EntitlementKind("event.mail"); !ok || kind.MaxOpen != 0 {
		t.Errorf("event.mail = %+v (%v), want a declaration with no cap", kind, ok)
	}

	if _, ok := r.EntitlementKind("not.declared"); ok {
		t.Error("EntitlementKind found a kind the document does not declare")
	}
	if got := r.EntitlementKinds(); len(got) != 2 || got[0] != "daily.box" || got[1] != "event.mail" {
		t.Errorf("EntitlementKinds() = %v, want [daily.box event.mail]", got)
	}

	// No document at all is a legal deployment: it accepts no kind, which is closed by default.
	empty, err := LoadEnv(goodCurrencies, "", goodClasses, "")
	if err != nil {
		t.Fatalf("Load without entitlements: %v", err)
	}
	if _, ok := empty.EntitlementKind("daily.box"); ok {
		t.Error("a kind is declared by a document that declares none")
	}
	if got := empty.EntitlementKinds(); len(got) != 0 {
		t.Errorf("EntitlementKinds() = %v on a set that declares none, want empty", got)
	}
}

// TestLoadRefusesBadEntitlements: a declaration that could mean two things is a container that
// refuses to start, the same treatment a class that pays nothing gets.
func TestLoadRefusesBadEntitlements(t *testing.T) {
	cases := []struct {
		name, entitlements, wantInMessage string
	}{
		{"bad kind name", `{"Daily Box":{"max_open":1}}`, "not 1-64 characters"},
		{"zero max_open", `{"daily.box":{"max_open":0}}`, "max_open 0"},
		{"negative max_open", `{"daily.box":{"max_open":-2}}`, "max_open -2"},
		{"long description", `{"daily.box":{"description":"` + strings.Repeat("x", 281) + `"}}`, "longer than 280"},
		{"unknown member", `{"daily.box":{"cap":1}}`, "unknown field"},
	}
	for _, tc := range cases {
		_, err := LoadEnvWithEntitlements(goodCurrencies, "", goodClasses, "", tc.entitlements)
		if err == nil {
			t.Errorf("%s: Load accepted the document", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantInMessage) {
			t.Errorf("%s: error %q does not mention %q", tc.name, err, tc.wantInMessage)
		}
	}
}
