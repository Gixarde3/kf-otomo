package rules

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Peer-hosted matches (economy.trust `p2p_host`): the developer's policy.
//
// otomo does not decide whom a game should believe about a match no platform server watched. A
// cooperative game whose worst cheat spoils one group's evening may trust its players; a game
// with a market may trust nobody. So the trust document says it:
//
//	"p2p_host": {
//	  "trust": "players",                 // none (default) | host | players
//	  "settle_after": "60s",              // reports stop counting this long after the match ends
//	  "facts": {                          // the developer's claim rules: what a fact pays
//	    "loot.pickup": {"class": "loot.{resource}", "count": "amount", "max_count": 5, "max_per_match": 200}
//	  },
//	  "outcome": {                        // what the host's outcome pays every present player
//	    "results": ["completed"],
//	    "classes_field": "reward_classes",
//	    "allowed_classes": ["mission.reward.*"],
//	    "max_classes": 8,
//	    "refuse_if": {"debug_commands": "1"}
//	  }
//	}
//
// trust: none pays nothing (reports are kept); host believes only the host (its outcome, and its
// own facts); players believes each player about their own facts, and the host about the outcome.
// Whatever this pays then goes through the same match-report path as a dedicated server's report:
// classes.max_per_match, match.*, budgets (tier p2p_host) and mode observe|enforce all apply.

// TierP2PHost is the tier of a peer-hosted match.
const TierP2PHost = "p2p_host"

// P2P trust levels.
const (
	P2PTrustNone    = "none"
	P2PTrustHost    = "host"
	P2PTrustPlayers = "players"
)

const (
	defaultSettleAfter = time.Minute
	maxSettleAfter     = 24 * time.Hour
	defaultMaxClasses  = 16
)

var placeholder = regexp.MustCompile(`\{([a-z0-9_]+)\}`)

type trustP2PDocument struct {
	Trust       string                      `json:"trust"`
	SettleAfter *Duration                   `json:"settle_after"`
	Facts       map[string]trustFactRuleDoc `json:"facts"`
	Outcome     *trustOutcomeRuleDoc        `json:"outcome"`
}

type trustFactRuleDoc struct {
	Class       string `json:"class"`
	Count       string `json:"count"`
	MaxCount    int64  `json:"max_count"`
	MaxPerMatch int64  `json:"max_per_match"`
}

type trustOutcomeRuleDoc struct {
	Results        []string          `json:"results"`
	ClassesField   string            `json:"classes_field"`
	Classes        []string          `json:"classes"`
	AllowedClasses []string          `json:"allowed_classes"`
	MaxClasses     int               `json:"max_classes"`
	RefuseIf       map[string]string `json:"refuse_if"`
}

// FactRule is what one reported fact pays its reporter.
type FactRule struct {
	// Class is the reward class, with {field} placeholders filled from the fact's fields.
	Class string
	// Count names the numeric field that says how many; empty means 1.
	Count string
	// MaxCount caps one fact's count; MaxPerMatch caps the sum per player per match (0: no cap).
	MaxCount    int64
	MaxPerMatch int64
}

// ResolveClass fills the placeholders; ok is false when a field is missing or not a plain token.
func (r FactRule) ResolveClass(fields map[string]any) (string, bool) {
	ok := true
	out := placeholder.ReplaceAllStringFunc(r.Class, func(m string) string {
		name := m[1 : len(m)-1]
		v, has := fields[name]
		if !has {
			ok = false
			return ""
		}
		var s string
		switch x := v.(type) {
		case string:
			s = x
		case float64:
			s = strconv.FormatFloat(x, 'f', -1, 64)
		case int:
			s = strconv.Itoa(x)
		case int64:
			s = strconv.FormatInt(x, 10)
		default:
			ok = false
			return ""
		}
		if s == "" || len(s) > 64 || !tokenPattern.MatchString(s) {
			ok = false
			return ""
		}
		return s
	})
	return out, ok
}

var tokenPattern = regexp.MustCompile(`^[a-zA-Z0-9._:-]+$`)

// FactCount is how many one fact claims, clamped to [1, MaxCount]; false when the field is absent
// or not a positive whole number.
func (r FactRule) FactCount(fields map[string]any) (int64, bool) {
	if r.Count == "" {
		return 1, true
	}
	v, ok := fields[r.Count].(float64)
	if !ok || v < 1 || v != float64(int64(v)) {
		return 0, false
	}
	n := int64(v)
	if r.MaxCount > 0 && n > r.MaxCount {
		n = r.MaxCount
	}
	return n, true
}

// OutcomeRule is what the host's outcome pays each player it marks present.
type OutcomeRule struct {
	Results        map[string]bool
	ClassesField   string
	Classes        []string
	AllowedClasses []string
	MaxClasses     int
	RefuseIf       map[string]string
}

// Allowed reports whether a class the host named may be paid.
func (o OutcomeRule) Allowed(class string) bool {
	for _, p := range o.AllowedClasses {
		if p == class || (strings.HasSuffix(p, "*") && strings.HasPrefix(class, strings.TrimSuffix(p, "*"))) {
			return true
		}
	}
	return false
}

// Refused reports whether the outcome's fields name a condition under which the match pays nothing.
func (o OutcomeRule) Refused(fields map[string]string) (string, bool) {
	for k, v := range o.RefuseIf {
		if fields[k] == v {
			return k, true
		}
	}
	return "", false
}

// P2PPolicy is the validated p2p_host section. The zero value is trust none.
type P2PPolicy struct {
	Trust       string
	SettleAfter time.Duration
	Facts       map[string]FactRule
	Outcome     *OutcomeRule
}

// Pays reports whether anything at all can be paid.
func (p P2PPolicy) Pays() bool { return p.Trust == P2PTrustHost || p.Trust == P2PTrustPlayers }

// BelievesFactsOf reports whether a fact reported by reporter is believed.
func (p P2PPolicy) BelievesFactsOf(reporterIsHost bool) bool {
	return p.Trust == P2PTrustPlayers || (p.Trust == P2PTrustHost && reporterIsHost)
}

// P2P returns the peer-hosted policy in force; trust none when the document has no p2p_host.
func (t *Trust) P2P() P2PPolicy {
	if t == nil || t.p2p == nil {
		return P2PPolicy{Trust: P2PTrustNone, SettleAfter: defaultSettleAfter}
	}
	return *t.p2p
}

// finishP2P validates the p2p_host section into t.p2p.
func (s *Set) finishP2P(doc *trustP2PDocument, t *Trust) []string {
	if doc == nil {
		return nil
	}
	where := NamespaceTrust + ": p2p_host"
	var problems []string
	p := &P2PPolicy{Trust: doc.Trust, SettleAfter: defaultSettleAfter, Facts: map[string]FactRule{}}
	switch p.Trust {
	case "":
		p.Trust = P2PTrustNone
	case P2PTrustNone, P2PTrustHost, P2PTrustPlayers:
	default:
		problems = append(problems, fmt.Sprintf("%s: trust %q must be none, host or players", where, doc.Trust))
	}
	if doc.SettleAfter != nil {
		if d := doc.SettleAfter.Std(); d < 0 || d > maxSettleAfter {
			problems = append(problems, fmt.Sprintf("%s: settle_after must be between 0 and %s", where, maxSettleAfter))
		} else {
			p.SettleAfter = d
		}
	}
	names := make([]string, 0, len(doc.Facts))
	for n := range doc.Facts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		f := doc.Facts[name]
		fw := fmt.Sprintf("%s: facts[%q]", where, name)
		if name == "" || len(name) > 64 || !tokenPattern.MatchString(name) {
			problems = append(problems, fmt.Sprintf("%s: a fact name is 1-64 of a-z A-Z 0-9 . _ : -", fw))
			continue
		}
		if f.Class == "" {
			problems = append(problems, fmt.Sprintf("%s: class is required", fw))
			continue
		}
		// A class with no placeholder must be declared now; a template is checked when it resolves.
		if !placeholder.MatchString(f.Class) {
			if _, ok := s.classes[f.Class]; !ok {
				problems = append(problems, fmt.Sprintf("%s: class %q is not a declared reward class", fw, f.Class))
				continue
			}
		}
		if f.MaxCount < 0 || f.MaxPerMatch < 0 {
			problems = append(problems, fmt.Sprintf("%s: max_count and max_per_match must not be negative", fw))
			continue
		}
		mc := f.MaxCount
		if mc == 0 {
			mc = 1
		}
		p.Facts[name] = FactRule{Class: f.Class, Count: f.Count, MaxCount: mc, MaxPerMatch: f.MaxPerMatch}
	}
	if o := doc.Outcome; o != nil {
		r := &OutcomeRule{Results: map[string]bool{}, ClassesField: o.ClassesField, AllowedClasses: o.AllowedClasses,
			MaxClasses: o.MaxClasses, RefuseIf: o.RefuseIf}
		for _, res := range o.Results {
			if res != "completed" && res != "failed" {
				problems = append(problems, fmt.Sprintf("%s: outcome.results entry %q must be completed or failed", where, res))
				continue
			}
			r.Results[res] = true
		}
		for _, c := range o.Classes {
			if _, ok := s.classes[c]; !ok {
				problems = append(problems, fmt.Sprintf("%s: outcome.classes names %q, not a declared reward class", where, c))
				continue
			}
			r.Classes = append(r.Classes, c)
		}
		if r.ClassesField != "" && len(r.AllowedClasses) == 0 {
			problems = append(problems, fmt.Sprintf("%s: outcome.classes_field needs allowed_classes (the host may only name those)", where))
		}
		if r.MaxClasses < 0 {
			problems = append(problems, fmt.Sprintf("%s: outcome.max_classes must not be negative", where))
		}
		if r.MaxClasses == 0 {
			r.MaxClasses = defaultMaxClasses
		}
		p.Outcome = r
	}
	if len(problems) == 0 {
		t.p2p = p
	}
	return problems
}
