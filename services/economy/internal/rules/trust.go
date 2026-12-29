package rules

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// NamespaceTrust is the fifth server-audience document (design 32 §5.3): what a game server may
// report and how much one player may earn from it. It is optional. Without it the economy behaves as
// it did before R0 (no match limits, every class payable through /grants) and counts nothing.
const NamespaceTrust = "economy.trust"

// The two modes. observe is the default for a document that omits it, so publishing a limit never
// turns it on by surprise.
const (
	TrustModeObserve = "observe"
	TrustModeEnforce = "enforce"
)

// TierDedicated is the tier of a match run on a platform game server, the only one R0 pays.
const TierDedicated = "dedicated"

// maxBudgetWindow bounds a budget window. A year of reward_budget rows summed per mint would be a
// scan nobody wants; a month is the longest period the design talks about.
const maxBudgetWindow = 31 * 24 * time.Hour

// TrustClass is what the trust document says about one reward class.
type TrustClass struct {
	// GrantRoute lets /internal/economy/grants pay this class. False (the default) means the class
	// is a match reward and reaches players only through a match report.
	GrantRoute bool
	// MaxPerMatch is the most times one player may be reported earning the class in one match; 0
	// means the class may not be reported at all.
	MaxPerMatch int64
}

// RewardBudget is the most one tier may pay one player of one unit inside Window. Unit is
// "item:<id>", "currency:<id>" or "matches" (the count of match reports that paid). Tier is
// "dedicated" or "*" for every tier; both bind and the stricter wins, as T3's wildcard does.
type RewardBudget struct {
	Tier   string
	Unit   string
	Amount int64
	Window time.Duration
}

// Trust is the validated economy.trust document. The zero value, and a nil *Trust, is "not
// configured": every check passes and nothing is counted.
type Trust struct {
	configured bool
	mode       string
	classes    map[string]TrustClass
	maxClasses int
	unitCaps   map[string]int64
	budgets    []RewardBudget
	p2p        *P2PPolicy
}

// Configured reports whether a trust document was published. An unconfigured trust checks nothing.
func (t *Trust) Configured() bool { return t != nil && t.configured }

// Mode is observe or enforce; observe when no document is published.
func (t *Trust) Mode() string {
	if t == nil || t.mode == "" {
		return TrustModeObserve
	}
	return t.mode
}

// Enforce reports whether a violation is refused rather than counted.
func (t *Trust) Enforce() bool { return t.Configured() && t.mode == TrustModeEnforce }

// Class returns the document's entry for a reward class. The second result is false when the
// document does not mention it, which for a configured document is itself a finding.
func (t *Trust) Class(name string) (TrustClass, bool) {
	if t == nil {
		return TrustClass{}, false
	}
	c, ok := t.classes[name]
	return c, ok
}

// MaxClasses is the most distinct classes one player may be paid for in one match; 0 means no limit.
func (t *Trust) MaxClasses() int {
	if t == nil {
		return 0
	}
	return t.maxClasses
}

// UnitCap is the most of a unit one player may be paid in one match, or 0 for no cap.
func (t *Trust) UnitCap(unit string) int64 {
	if t == nil {
		return 0
	}
	return t.unitCaps[unit]
}

// Budgets returns every budget that binds a tier, in a stable order.
func (t *Trust) Budgets(tier string) []RewardBudget {
	if t == nil {
		return nil
	}
	var out []RewardBudget
	for _, b := range t.budgets {
		if b.Tier == tier || b.Tier == "*" {
			out = append(out, b)
		}
	}
	return out
}

// BudgetUnits lists the units any budget names, so the ledger records usage only for those.
func (t *Trust) BudgetUnits() map[string]bool {
	out := map[string]bool{}
	if t == nil {
		return out
	}
	for _, b := range t.budgets {
		out[b.Unit] = true
	}
	return out
}

// Trust returns the economy.trust document in force; never nil, and unconfigured when none was
// published.
func (s *Set) Trust() *Trust {
	if s == nil || s.trust == nil {
		return &Trust{mode: TrustModeObserve}
	}
	return s.trust
}

// trustDocument is the economy.trust namespace.
type trustDocument struct {
	Mode    string                        `json:"mode"`
	Classes map[string]trustClassDocument `json:"classes"`
	Match   *trustMatchDocument           `json:"match"`
	Budgets []trustBudgetDocument         `json:"budgets"`
	P2PHost *trustP2PDocument             `json:"p2p_host"`
}

type trustClassDocument struct {
	GrantRoute  bool  `json:"grant_route"`
	MaxPerMatch int64 `json:"max_per_match"`
}

type trustMatchDocument struct {
	MaxClasses int              `json:"max_classes"`
	MaxUnits   map[string]int64 `json:"max_units"`
}

type trustBudgetDocument struct {
	Tier   string    `json:"tier"`
	Unit   string    `json:"unit"`
	Amount int64     `json:"amount"`
	Window *Duration `json:"window"`
}

// finishTrust validates the trust document against the declared classes, items and currencies, so
// a name it mentions that the rules do not declare is a load failure, and builds s.trust.
func (s *Set) finishTrust() []string {
	if s.pendingTrust == nil {
		return nil
	}
	doc := *s.pendingTrust
	var problems []string
	t := &Trust{configured: true, mode: doc.Mode, classes: map[string]TrustClass{}, unitCaps: map[string]int64{}}

	switch t.mode {
	case "":
		t.mode = TrustModeObserve
	case TrustModeObserve, TrustModeEnforce:
	default:
		problems = append(problems, fmt.Sprintf("%s: mode %q must be %q or %q", NamespaceTrust, doc.Mode, TrustModeObserve, TrustModeEnforce))
	}

	for name, c := range doc.Classes {
		if _, ok := s.classes[name]; !ok {
			problems = append(problems, fmt.Sprintf("%s: class %q is not a declared reward class", NamespaceTrust, name))
			continue
		}
		if c.MaxPerMatch < 0 {
			problems = append(problems, fmt.Sprintf("%s: class %q has max_per_match %d; it must not be negative", NamespaceTrust, name, c.MaxPerMatch))
			continue
		}
		t.classes[name] = TrustClass{GrantRoute: c.GrantRoute, MaxPerMatch: c.MaxPerMatch}
	}

	if m := doc.Match; m != nil {
		if m.MaxClasses < 0 {
			problems = append(problems, fmt.Sprintf("%s: match.max_classes %d must not be negative", NamespaceTrust, m.MaxClasses))
		}
		t.maxClasses = m.MaxClasses
		for unit, limit := range m.MaxUnits {
			if unit == "matches" {
				problems = append(problems, fmt.Sprintf("%s: match.max_units cannot name %q; that unit is only for budgets", NamespaceTrust, unit))
				continue
			}
			if p := s.checkTrustUnit(unit); p != "" {
				problems = append(problems, fmt.Sprintf("%s: match.max_units: %s", NamespaceTrust, p))
				continue
			}
			if limit <= 0 {
				problems = append(problems, fmt.Sprintf("%s: match.max_units[%q] is %d; it must be positive", NamespaceTrust, unit, limit))
				continue
			}
			t.unitCaps[unit] = limit
		}
	}

	seen := map[string]bool{}
	for i, b := range doc.Budgets {
		where := fmt.Sprintf("%s: budgets[%d]", NamespaceTrust, i)
		tier := b.Tier
		if tier == "" {
			tier = TierDedicated
		}
		if tier != TierDedicated && tier != TierP2PHost && tier != "*" {
			problems = append(problems, fmt.Sprintf("%s: tier %q must be %q, %q or *", where, b.Tier, TierDedicated, TierP2PHost))
			continue
		}
		if b.Unit != "matches" {
			if p := s.checkTrustUnit(b.Unit); p != "" {
				problems = append(problems, fmt.Sprintf("%s: %s", where, p))
				continue
			}
		}
		if b.Amount <= 0 {
			problems = append(problems, fmt.Sprintf("%s: amount %d must be positive", where, b.Amount))
			continue
		}
		if b.Window == nil || b.Window.Std() <= 0 || b.Window.Std() > maxBudgetWindow {
			problems = append(problems, fmt.Sprintf("%s: window must be a duration between 1ns and %s", where, maxBudgetWindow))
			continue
		}
		id := fmt.Sprintf("%s|%s|%d", tier, b.Unit, b.Window.Std())
		if seen[id] {
			problems = append(problems, fmt.Sprintf("%s: tier %q unit %q window %s is declared twice", where, tier, b.Unit, b.Window.Std()))
			continue
		}
		seen[id] = true
		t.budgets = append(t.budgets, RewardBudget{Tier: tier, Unit: b.Unit, Amount: b.Amount, Window: b.Window.Std()})
	}
	sort.Slice(t.budgets, func(i, j int) bool {
		a, b := t.budgets[i], t.budgets[j]
		if a.Tier != b.Tier {
			return a.Tier < b.Tier
		}
		if a.Unit != b.Unit {
			return a.Unit < b.Unit
		}
		return a.Window < b.Window
	})

	problems = append(problems, s.finishP2P(doc.P2PHost, t)...)

	if len(problems) == 0 {
		s.trust = t
	}
	return problems
}

// checkTrustUnit says what is wrong with a unit name ("" when it is fine): it must be item:<id> of
// a declared item or currency:<id> of a declared currency.
func (s *Set) checkTrustUnit(unit string) string {
	switch {
	case strings.HasPrefix(unit, "item:"):
		if _, ok := s.items[strings.TrimPrefix(unit, "item:")]; !ok {
			return fmt.Sprintf("unit %q names an item the rules do not declare", unit)
		}
	case strings.HasPrefix(unit, "currency:"):
		if !s.known[strings.TrimPrefix(unit, "currency:")] {
			return fmt.Sprintf("unit %q names a currency the rules do not declare", unit)
		}
	default:
		return fmt.Sprintf("unit %q must be item:<id> or currency:<id>", unit)
	}
	return ""
}
