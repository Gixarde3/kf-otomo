package rules

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"time"
)

// Limits on a trigger list. They bound the work one fact report can ask of the evaluator, like the
// condition budgets do.
const (
	maxTriggers     = 64
	maxTriggerPicks = 16
	// MaxPickWeightTotal bounds the sum of a weighted trigger's pick weights.
	MaxPickWeightTotal = 1_000_000
	// maxTriggerMeta bounds the fact fields one trigger copies into a minted row's meta.
	maxTriggerMeta = 16
)

// Meta keys the platform writes itself; a copied fact field may not take their place.
var reservedMetaKeys = map[string]bool{"fact": true, "trigger": true}

// EntitlementTrigger mints one entitlement of Kind when a report of fact On satisfies When. The
// first Pick whose own condition holds decides the class and the delay, unless the picks carry
// weights: then one of the matching picks is drawn with probability proportional to its weight.
//
// It moves "when does a player get one" out of a game server and into the document: the server
// reports what happened, and the policy that turns that into a reward owed lives here, under the
// same guards as any other mint.
type EntitlementTrigger struct {
	// Index is the trigger's position in the document. It is part of the mint key, so reordering
	// triggers in a published document changes the keys future reports derive.
	Index int
	On    string
	When  *Condition
	Kind  string
	Pick  []TriggerPick
	// Meta names the declared fact fields copied into the minted entitlement's meta.
	Meta []string
	// Weighted is true when every pick carries a weight (validation makes it all or none).
	Weighted bool
}

// TriggerPick is one candidate outcome of a trigger.
type TriggerPick struct {
	When  *Condition
	Class string
	Delay time.Duration
	// Weight is the pick's share in a weighted draw; 0 on an unweighted trigger.
	Weight int64
}

// Choose returns the first pick whose condition holds for values (or that has none). A weighted
// trigger needs the report's key to draw; use ChooseFor.
func (t EntitlementTrigger) Choose(values Values) (TriggerPick, bool) {
	for _, p := range t.Pick {
		if p.When == nil || p.When.Match(values) {
			return p, true
		}
	}
	return TriggerPick{}, false
}

// ChooseFor decides the pick for one report. Without weights it is Choose. With weights it draws
// among the picks whose condition holds, in proportion to their weights. The draw is a pure
// function of (factKey, trigger index): the first 8 bytes of SHA-256 over the index (8 bytes,
// big-endian) followed by the key, reduced modulo the total weight of the eligible picks. A replay
// of the same key therefore chooses the same pick, with no process-global state.
func (t EntitlementTrigger) ChooseFor(values Values, factKey string) (TriggerPick, bool) {
	if !t.Weighted {
		return t.Choose(values)
	}
	var eligible []TriggerPick
	var total int64
	for _, p := range t.Pick {
		if p.When == nil || p.When.Match(values) {
			eligible = append(eligible, p)
			total += p.Weight
		}
	}
	if total == 0 {
		return TriggerPick{}, false
	}
	h := sha256.New()
	var idx [8]byte
	binary.BigEndian.PutUint64(idx[:], uint64(t.Index))
	h.Write(idx[:])
	h.Write([]byte(factKey))
	draw := int64(binary.BigEndian.Uint64(h.Sum(nil)[:8]) % uint64(total))
	for _, p := range eligible {
		if draw < p.Weight {
			return p, true
		}
		draw -= p.Weight
	}
	return eligible[len(eligible)-1], true // unreachable: draw < total
}

// Matches reports whether the trigger's own condition holds for values.
func (t EntitlementTrigger) Matches(values Values) bool {
	return t.When == nil || t.When.Match(values)
}

type triggerDocument struct {
	On   string         `json:"on"`
	When *Condition     `json:"when"`
	Kind string         `json:"kind"`
	Pick []pickDocument `json:"pick"`
	Meta []string       `json:"meta"`
}

type pickDocument struct {
	When   *Condition `json:"when"`
	Class  string     `json:"class"`
	Delay  *Duration  `json:"delay"`
	Weight *int64     `json:"weight"`
}

// TriggersForFact lists the triggers listening to one fact, in document order.
func (s *Set) TriggersForFact(fact string) []EntitlementTrigger {
	if s == nil {
		return nil
	}
	var out []EntitlementTrigger
	for _, t := range s.triggers {
		if t.On == fact {
			out = append(out, t)
		}
	}
	return out
}

// EntitlementTriggers lists every trigger, in document order.
func (s *Set) EntitlementTriggers() []EntitlementTrigger {
	if s == nil {
		return nil
	}
	return append([]EntitlementTrigger(nil), s.triggers...)
}

// finishTriggers validates the triggers once the tasks document (which declares the facts) and the
// kinds are in. Every cross-reference is closed: the fact, the kind, each class, each condition's
// fields and each delay against the kind's own guards, so a trigger that could only ever be refused
// is a refused release rather than a metric nobody reads.
func (s *Set) finishTriggers() []string {
	var problems []string
	if len(s.pendingTriggers) > maxTriggers {
		return []string{fmt.Sprintf("entitlement_triggers lists %d triggers; at most %d", len(s.pendingTriggers), maxTriggers)}
	}
	for i, doc := range s.pendingTriggers {
		where := fmt.Sprintf("entitlement_triggers[%d]", i)
		fact, ok := s.facts[doc.On]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s listens to %q, which is not a fact declared in %s", where, doc.On, NamespaceTasks))
			continue
		}
		kind, ok := s.kinds[doc.Kind]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s mints kind %q, which is not a declared entitlement kind", where, doc.Kind))
			continue
		}
		bad := false
		note := func(format string, a ...any) {
			problems = append(problems, fmt.Sprintf(where+" "+format, a...))
			bad = true
		}
		trigger := EntitlementTrigger{Index: i, On: doc.On, When: doc.When, Kind: doc.Kind}
		if doc.When != nil {
			if p := validateCondition(*doc.When, fact, where+".when"); len(p) > 0 {
				problems = append(problems, p...)
				bad = true
			}
		}
		switch {
		case len(doc.Pick) == 0:
			note("has no pick; give at least one {class, delay}")
		case len(doc.Pick) > maxTriggerPicks:
			note("has %d picks; at most %d", len(doc.Pick), maxTriggerPicks)
		}
		weighted := 0
		var weightTotal int64
		for _, p := range doc.Pick {
			if p.Weight != nil {
				weighted++
			}
		}
		if weighted > 0 && weighted != len(doc.Pick) {
			note("gives a weight to %d of its %d picks; either every pick has a weight or none does", weighted, len(doc.Pick))
		}
		trigger.Weighted = weighted > 0 && weighted == len(doc.Pick)
		seenMeta := map[string]bool{}
		if len(doc.Meta) > maxTriggerMeta {
			note("copies %d fields into meta; at most %d", len(doc.Meta), maxTriggerMeta)
		}
		for j, name := range doc.Meta {
			switch {
			case reservedMetaKeys[name]:
				note("meta[%d] %q is written by the platform and cannot be a copied field", j, name)
			case seenMeta[name]:
				note("meta[%d] lists %q twice", j, name)
			default:
				if _, declared := fact.FieldTypeOf(name); !declared {
					note("meta[%d] names %q, which is not a field of fact %q (its fields are %v)", j, name, doc.On, fact.FieldsInOrder())
				}
			}
			seenMeta[name] = true
		}
		trigger.Meta = append([]string(nil), doc.Meta...)
		for j, p := range doc.Pick {
			pw := fmt.Sprintf("%s.pick[%d]", where, j)
			if p.When != nil {
				if cp := validateCondition(*p.When, fact, pw+".when"); len(cp) > 0 {
					problems = append(problems, cp...)
					bad = true
				}
			}
			if s.classes[p.Class].Name == "" {
				problems = append(problems, fmt.Sprintf("%s names class %q, which is not a declared reward class", pw, p.Class))
				bad = true
			} else if !kind.AllowsClass(p.Class) {
				problems = append(problems, fmt.Sprintf("%s names class %q, which kind %q does not allow (its classes are %v)", pw, p.Class, doc.Kind, kind.Classes))
				bad = true
			}
			var delay time.Duration
			if p.Delay != nil {
				delay = p.Delay.Std()
			}
			switch {
			case delay < 0:
				problems = append(problems, fmt.Sprintf("%s has delay %s; it must not be negative", pw, delay))
				bad = true
			case kind.Delay != nil && !kind.Delay.Allows(delay):
				problems = append(problems, fmt.Sprintf("%s has delay %s, outside kind %q's delay bounds; the mint would always be refused", pw, delay, doc.Kind))
				bad = true
			}
			var weight int64
			if p.Weight != nil {
				weight = *p.Weight
				if weight < 1 {
					problems = append(problems, fmt.Sprintf("%s has weight %d; a weight is a positive integer", pw, weight))
					bad = true
				}
				weightTotal += weight
			}
			trigger.Pick = append(trigger.Pick, TriggerPick{When: p.When, Class: p.Class, Delay: delay, Weight: weight})
		}
		if weightTotal > MaxPickWeightTotal {
			note("has pick weights totalling %d; at most %d", weightTotal, MaxPickWeightTotal)
		}
		if !bad {
			s.triggers = append(s.triggers, trigger)
		}
	}
	return problems
}
