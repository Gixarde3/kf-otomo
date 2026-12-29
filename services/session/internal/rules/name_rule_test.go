package rules

import (
	"errors"
	"strings"
	"testing"
)

// TestCheckNamesTheRuleThatFailed: each refusal says which rule it broke, so PATCH /me can put
// it in details.rule. Reserved still marks the reserved list for GET /names/check.
func TestCheckNamesTheRuleThatFailed(t *testing.T) {
	n := Defaults().Names
	for _, tt := range []struct {
		name, rule string
		reserved   bool
	}{
		{"\xff\xfe", RuleEncoding, false},
		{"ab", RuleLength, false},
		{strings.Repeat("a", 17), RuleLength, false},
		{"no spaces", RuleCharacters, false},
		{"STAFF", RuleReserved, true},
	} {
		_, err := n.Check(tt.name)
		var ne *NameError
		if !errors.As(err, &ne) {
			t.Errorf("Check(%q) = %v, want a NameError", tt.name, err)
			continue
		}
		if ne.Rule != tt.rule || ne.Reserved != tt.reserved {
			t.Errorf("Check(%q) rule %q reserved %v, want %q %v", tt.name, ne.Rule, ne.Reserved, tt.rule, tt.reserved)
		}
	}
	if _, err := n.Check("Tanuki"); err != nil {
		t.Errorf("Check(Tanuki) = %v, want nil", err)
	}
}
