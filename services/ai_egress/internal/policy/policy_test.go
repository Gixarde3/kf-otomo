package policy

import (
	"strings"
	"testing"
)

func TestDefaultIsOff(t *testing.T) {
	p, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range FeatureNames() {
		if _, on := p.Feature(name); on {
			t.Errorf("%s is on by default", name)
		}
	}
	if p.StaffBudget("admin").Allows() {
		t.Error("admin has a budget by default")
	}
}

func TestParse(t *testing.T) {
	p, err := Parse([]byte(`{"allowed_models":["m1"],
		"features":{"chat_translation":{"enabled":true,"model":"m1","daily":{"requests":10,"tokens":1000}},
		            "localization_draft":{"enabled":true,"model":"m1","daily":{"requests":0,"tokens":1000}}},
		"staff_daily":{"live_ops":{"requests":5,"tokens":500}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, on := p.Feature(FeatureChatTranslation); !on {
		t.Error("chat_translation is off")
	}
	if _, on := p.Feature(FeatureLocalizationDraft); on {
		t.Error("a feature with no requests in its budget is on")
	}
	if b := p.StaffBudget("live_ops"); b.Requests != 5 {
		t.Errorf("live_ops budget = %+v", b)
	}
}

func TestParseRefuses(t *testing.T) {
	for _, tc := range []struct{ doc, want string }{
		{`{"features":{"free_chat":{"enabled":true}}}`, "no such feature"},
		{`{"features":{"chat_translation":{"enabled":true,"model":"m2","daily":{"requests":1,"tokens":1}}}}`, "not in allowed_models"},
		{`{"features":{"chat_translation":{"daily":{"requests":-1,"tokens":1}}}}`, "negative"},
		{`{"staff_daily":{"owner":{"requests":1,"tokens":1}}}`, "not a staff role"},
		{`{"budget":{}}`, "unknown field"},
		{`{"allowed_models":["has space"]}`, "not a model name"},
	} {
		if _, err := Parse([]byte(tc.doc)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Parse(%s) = %v, want %q", tc.doc, err, tc.want)
		}
	}
}

// The owner of each feature is fixed in code: a player feature is the deployment's, a staff feature
// the team's.
func TestOwners(t *testing.T) {
	if Features[FeatureChatTranslation] != OwnerDeployment || Features[FeatureLocalizationDraft] != OwnerTeam {
		t.Fatalf("owners = %v", Features)
	}
}
