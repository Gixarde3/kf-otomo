// Package policy is the deployment's AI policy: which features are on, which key each one is paid
// with, which models may be called, and how much each feature and each staff member may spend in a
// day (design/45-ai-features.md §4 and §5).
//
// The policy is the operator's file (AI_EGRESS_POLICY_FILE), read once at start-up. Everything in it
// defaults to off: a deployment that sets nothing makes no provider call. A feature the file does not
// name is off, a feature with no budget is off, and a model the allowed list does not name is
// refused even when a feature asks for it.
package policy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

// Owner is whose key pays for a feature (design/45 §4).
type Owner string

const (
	// OwnerDeployment is the deployment's own key: player-facing features, where the caller is a
	// service acting for a player and no staff member is involved.
	OwnerDeployment Owner = "deployment"
	// OwnerTeam is the team's key: staff features, called by a signed-in staff member and charged to
	// that person's role budget as well as the feature's.
	OwnerTeam Owner = "team"
)

// The features the service knows. A feature is a fixed purpose with a fixed prompt; there is no
// free-form "call the model" feature, so what leaves the deployment is always one of these shapes.
const (
	FeatureChatTranslation   = "chat_translation"
	FeatureLocalizationDraft = "localization_draft"
)

// Features lists every feature with its owner. The owner is part of the code, not the file: a
// player-facing feature charged to a staff member's budget (or the reverse) would make the budgets
// mean nothing.
var Features = map[string]Owner{
	FeatureChatTranslation:   OwnerDeployment,
	FeatureLocalizationDraft: OwnerTeam,
}

// Budget is a daily allowance. Zero in either field means none: a budget is an allowance, not a
// limit to be lifted, so the zero value spends nothing.
type Budget struct {
	Requests int64 `json:"requests"`
	Tokens   int64 `json:"tokens"`
}

// Allows reports whether the budget admits anything at all.
func (b Budget) Allows() bool { return b.Requests > 0 && b.Tokens > 0 }

// Feature is one feature's settings.
type Feature struct {
	Enabled bool `json:"enabled"`
	// Model is the provider's model name the feature calls; it must be in AllowedModels.
	Model string `json:"model"`
	// Daily is the whole deployment's allowance for this feature, across every caller.
	Daily Budget `json:"daily"`
	// MaxOutputTokens bounds one answer.
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
}

// Policy is the whole file.
type Policy struct {
	// AllowedModels are the only model names any feature may call.
	AllowedModels []string `json:"allowed_models"`
	// Features by name; a feature absent here is off.
	Features map[string]Feature `json:"features"`
	// StaffDaily is each staff member's daily allowance for team-key features, by their highest
	// role (viewer, live_ops, admin). A role absent here gets nothing.
	StaffDaily map[string]Budget `json:"staff_daily"`
}

// Default is the policy with nothing on.
func Default() *Policy {
	return &Policy{Features: map[string]Feature{}, StaffDaily: map[string]Budget{}}
}

var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,127}$`)

// Parse reads and checks a policy document. Unknown fields are refused, so a misspelt budget is an
// error and not a feature with no limit.
func Parse(raw []byte) (*Policy, error) {
	p := Default()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(p); err != nil {
		return nil, fmt.Errorf("the AI policy is not valid JSON of the documented shape: %w", err)
	}
	if p.Features == nil {
		p.Features = map[string]Feature{}
	}
	if p.StaffDaily == nil {
		p.StaffDaily = map[string]Budget{}
	}
	var problems []string
	allowed := map[string]bool{}
	for _, m := range p.AllowedModels {
		if !modelPattern.MatchString(m) {
			problems = append(problems, fmt.Sprintf("allowed_models: %q is not a model name", m))
		}
		allowed[m] = true
	}
	names := make([]string, 0, len(p.Features))
	for name := range p.Features {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f := p.Features[name]
		if _, known := Features[name]; !known {
			problems = append(problems, fmt.Sprintf("features.%s: no such feature (known: %s)", name, strings.Join(FeatureNames(), ", ")))
			continue
		}
		if f.Daily.Requests < 0 || f.Daily.Tokens < 0 {
			problems = append(problems, fmt.Sprintf("features.%s.daily: a budget may not be negative", name))
		}
		if f.MaxOutputTokens < 0 || f.MaxOutputTokens > 32000 {
			problems = append(problems, fmt.Sprintf("features.%s.max_output_tokens: 0 to 32000", name))
		}
		if f.Enabled && !allowed[f.Model] {
			problems = append(problems, fmt.Sprintf("features.%s.model: %q is not in allowed_models", name, f.Model))
		}
	}
	for role, b := range p.StaffDaily {
		switch role {
		case "viewer", "live_ops", "admin":
		default:
			problems = append(problems, fmt.Sprintf("staff_daily.%s: not a staff role (viewer, live_ops, admin)", role))
		}
		if b.Requests < 0 || b.Tokens < 0 {
			problems = append(problems, fmt.Sprintf("staff_daily.%s: a budget may not be negative", role))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("invalid AI policy: %s", strings.Join(problems, "; "))
	}
	return p, nil
}

// Load reads the policy file; "" is the default policy (nothing on).
func Load(path string) (*Policy, error) {
	if path == "" {
		return Default(), nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read AI_EGRESS_POLICY_FILE: %w", err)
	}
	return Parse(raw)
}

// FeatureNames is every known feature, sorted.
func FeatureNames() []string {
	out := make([]string, 0, len(Features))
	for n := range Features {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ModelAllowed reports whether model is on the deployment's list.
func (p *Policy) ModelAllowed(model string) bool {
	for _, m := range p.AllowedModels {
		if m == model {
			return true
		}
	}
	return false
}

// Feature returns a feature's settings; ok is false when it is unknown or off. A feature that is
// enabled with an empty budget is reported off too: it could never make a call.
func (p *Policy) Feature(name string) (Feature, bool) {
	f, present := p.Features[name]
	if !present || !f.Enabled || !f.Daily.Allows() {
		return f, false
	}
	return f, p.ModelAllowed(f.Model)
}

// StaffBudget is the daily allowance of a staff member whose highest role is role.
func (p *Policy) StaffBudget(role string) Budget {
	return p.StaffDaily[role]
}
