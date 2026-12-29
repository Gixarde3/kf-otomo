package experiment

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEligibilityEvaluates(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		expr string
		p    Player
		want bool
	}{
		{"", Player{}, true},
		{"player.days_since_signup < 1", Player{DaysSinceSignup: 0}, true},
		{"player.days_since_signup < 1", Player{DaysSinceSignup: 3}, false},
		{"player.country in ['DE', 'FR'] && player.platform == 'windows'", Player{Country: "FR", Platform: "windows"}, true},
		{"player.channel == 'live' && now.getDayOfWeek('UTC') == 3", Player{Channel: "live"}, true},
		{"'vip' in player.ext && player.ext.vip == true", Player{Ext: map[string]any{"vip": true}}, true},
		{"'vip' in player.ext && player.ext.vip == true", Player{}, false},
	}
	for _, tc := range cases {
		e, err := CompileEligibility(tc.expr)
		if err != nil {
			t.Fatalf("CompileEligibility(%q): %v", tc.expr, err)
		}
		got, err := e.Eligible(tc.p, now)
		if err != nil || got != tc.want {
			t.Errorf("Eligible(%q, %+v) = %v, %v; want %v", tc.expr, tc.p, got, err, tc.want)
		}
	}
}

func TestEligibilityRuntimeErrorIsNotEligible(t *testing.T) {
	e, err := CompileEligibility("player.ext.level > 3")
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Eligible(Player{}, time.Now())
	if got || !errors.Is(err, ErrEligibility) {
		t.Errorf("Eligible with a missing ext key = %v, %v; want false and ErrEligibility", got, err)
	}
}

func TestValidateCompilesEligibility(t *testing.T) {
	cases := map[string]string{
		"player.days_since_signup <": "does not compile",
		"player.age > 3":             "undeclared reference",
		"player.days_since_signup":   "must answer bool",
		"player.country > 1":         "does not compile",
		"[1,2,3,4,5,6,7,8,9,10].all(a, [1,2,3,4,5,6,7,8,9,10].all(b, [1,2,3,4,5,6,7,8,9,10].all(c, [1,2,3,4,5,6,7,8,9,10].all(d, a+b+c+d >= 0))))": "the budget is",
	}
	for expr, want := range cases {
		problems := Validate(doc(with(t, map[string]any{"eligibility": expr})))
		if len(problems) != 1 || problems[0].Pointer != "/experiments/0/eligibility" || !strings.Contains(problems[0].Message, want) {
			t.Errorf("eligibility %q: problems = %+v; want one at /experiments/0/eligibility containing %q", expr, problems, want)
		}
	}
	if p := Validate(doc(with(t, map[string]any{"eligibility": ""}))); p != nil {
		t.Errorf("empty eligibility refused: %+v", p)
	}
}
