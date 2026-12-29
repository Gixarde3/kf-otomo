package rules

import (
	"fmt"
	"time"
)

// loadKindGuards validates the optional guards of one entitlement kind into declared and returns
// the problems it found. A kind that declares none of them comes back exactly as it did before the
// guards existed, which is what keeps an existing document's behaviour unchanged.
func (s *Set) loadKindGuards(kind string, spec entitlementKindDocument, declared *EntitlementKind) []string {
	var problems []string

	if spec.Classes != nil {
		if len(spec.Classes) == 0 {
			problems = append(problems, fmt.Sprintf("entitlement kind %q has an empty classes list; omit it to allow any class", kind))
		}
		seen := map[string]bool{}
		for _, class := range spec.Classes {
			switch {
			case seen[class]:
				problems = append(problems, fmt.Sprintf("entitlement kind %q lists class %q twice", kind, class))
			case s.classes[class].Name == "":
				problems = append(problems, fmt.Sprintf("entitlement kind %q allows class %q, which is not a declared reward class", kind, class))
			}
			seen[class] = true
		}
		declared.Classes = append([]string(nil), spec.Classes...)
	}

	if spec.MintLimit != nil {
		ml := spec.MintLimit
		switch {
		case ml.Count <= 0:
			problems = append(problems, fmt.Sprintf("entitlement kind %q has mint_limit count %d; it must be positive (omit mint_limit for no cap)", kind, ml.Count))
		case ml.Window == nil || ml.Window.Std() <= 0:
			problems = append(problems, fmt.Sprintf("entitlement kind %q has mint_limit with no positive window (a Go duration such as \"24h\")", kind))
		default:
			declared.MintLimit = &MintLimit{Count: ml.Count, Window: ml.Window.Std()}
		}
	}

	if spec.Delay != nil {
		d := spec.Delay
		if d.Min == nil && d.Max == nil {
			problems = append(problems, fmt.Sprintf("entitlement kind %q has an empty delay; give a min, a max or both", kind))
		} else {
			bounds := Delay{}
			if d.Min != nil {
				v := d.Min.Std()
				if v < 0 {
					problems = append(problems, fmt.Sprintf("entitlement kind %q has delay min %s; it must not be negative", kind, v))
				}
				bounds.Min = &v
			}
			if d.Max != nil {
				v := d.Max.Std()
				if v <= 0 {
					problems = append(problems, fmt.Sprintf("entitlement kind %q has delay max %s; it must be positive", kind, v))
				}
				bounds.Max = &v
			}
			if bounds.Min != nil && bounds.Max != nil && *bounds.Min > *bounds.Max {
				problems = append(problems, fmt.Sprintf("entitlement kind %q has delay min %s above max %s", kind, *bounds.Min, *bounds.Max))
			}
			declared.Delay = &bounds
		}
	}
	problems = append(problems, s.loadEarlyClaim(kind, spec.EarlyClaim, declared)...)
	return problems
}

// minEarlyPer is the finest price step allowed. It keeps ceil(remaining / per) a small number, so
// a price cannot be made to overflow by writing "1ns".
const minEarlyPer = time.Second

func (s *Set) loadEarlyClaim(kind string, doc *earlyClaimDocument, declared *EntitlementKind) []string {
	if doc == nil {
		return nil
	}
	var problems []string
	if len(doc.Cost) == 0 {
		problems = append(problems, fmt.Sprintf("entitlement kind %q has an early_claim with no cost; give at least one {currency, amount}", kind))
	}
	seen := map[string]bool{}
	cost := make([]EarlyCost, 0, len(doc.Cost))
	for _, c := range doc.Cost {
		switch {
		case !s.known[c.Currency]:
			problems = append(problems, fmt.Sprintf("entitlement kind %q early_claim costs %q, which is not a declared currency", kind, c.Currency))
		case c.Amount <= 0:
			problems = append(problems, fmt.Sprintf("entitlement kind %q early_claim costs %d %s; it must be positive", kind, c.Amount, c.Currency))
		case seen[c.Currency]:
			problems = append(problems, fmt.Sprintf("entitlement kind %q early_claim lists %q twice", kind, c.Currency))
		default:
			cost = append(cost, EarlyCost{Currency: c.Currency, Amount: c.Amount})
		}
		seen[c.Currency] = true
	}
	var per time.Duration
	if doc.Per != nil {
		per = doc.Per.Std()
		if per < minEarlyPer {
			problems = append(problems, fmt.Sprintf("entitlement kind %q early_claim per is %s; it must be at least %s (omit it to charge once)", kind, per, minEarlyPer))
		}
	}
	if len(problems) == 0 {
		declared.EarlyClaim = &EarlyClaim{Cost: cost, Per: per}
	}
	return problems
}
