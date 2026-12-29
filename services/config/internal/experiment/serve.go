package experiment

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// Serving a player their variants (design/37 §10). This file imports only the standard library
// and the types in definition.go, so Session and the economy copy it as they copy assign.go, and
// ci/scripts/shared-package-drift.sh keeps the copies identical.

// Assignment is the variant one player is in for one experiment.
type Assignment struct {
	Experiment string `json:"experiment"`
	Variant    string `json:"variant"`
}

// Serving reports whether d is inside its window [StartsAt, EndsAt) at now. Outside it nobody
// is in the experiment and everyone sees the default behaviour.
func (d Definition) Serving(now time.Time) bool {
	return !now.Before(d.StartsAt) && now.Before(d.EndsAt)
}

// Conditional reports whether d has an eligibility expression, so that who is in it depends on
// facts about the player (eligibility.go) and not on the bucket alone.
func (d Definition) Conditional() bool {
	return strings.TrimSpace(d.Eligibility) != ""
}

// Conditional answers a conditional experiment's variant for one player: the variant they are
// in, or "" when they are not in it. The service that holds the player's facts decides (Session
// evaluates the eligibility expression, and keeps an enrolled player in their variant); a nil
// Conditional puts the player in no conditional experiment.
type ConditionalVariant func(d Definition) string

// Assignments is every experiment of doc that playerID is in at now, in the document's order.
// An unconditional experiment that is serving puts the player in the variant their bucket owns
// (Assign); a conditional one asks conditional. An experiment the player is in no variant of is
// left out: the player sees the default behaviour.
func Assignments(doc Document, playerID string, now time.Time, conditional ConditionalVariant) []Assignment {
	var out []Assignment
	for _, d := range doc.Experiments {
		if !d.Serving(now) {
			continue
		}
		v := ""
		switch {
		case !d.Conditional():
			v = Assign(d, playerID)
		case conditional != nil:
			v = conditional(d)
		}
		if v != "" {
			out = append(out, Assignment{Experiment: d.ID, Variant: v})
		}
	}
	return out
}

// Find returns the experiment called id.
func (doc Document) Find(id string) (Definition, bool) {
	for _, d := range doc.Experiments {
		if d.ID == id {
			return d, true
		}
	}
	return Definition{}, false
}

// HasVariant reports whether d declares a variant called id.
func (d Definition) HasVariant(id string) bool {
	for _, v := range d.Variants {
		if v.ID == id {
			return true
		}
	}
	return false
}

// Variant points (design/37 §10.2). One release carries every variant's values: any JSON
// object in a config document may be a variant point, an object with the two members below.
//
//	{ "price": 100, "$experiment": "price_test", "$variants": { "cheap": { "price": 80 } } }
//
// For a player in variant v of the experiment, the point is the object without its two
// markers, with the members of $variants[v] put in place of the members of the same name. For
// every other player (not enrolled, the experiment not serving, a variant the point does not
// list), it is the object without its markers: the values as written are the control's.
const (
	PointExperiment = "$experiment"
	PointVariants   = "$variants"
)

// Point is one variant point found in a document.
type Point struct {
	// Pointer is the JSON Pointer of the object that is the point.
	Pointer    string
	Experiment string
	// Variants are the variant ids the point lists, sorted.
	Variants []string
	// Malformed says why the point cannot be resolved, or "" when it can: a $experiment that is
	// not a string, or a $variants that is not an object of objects, or one marker without the
	// other.
	Malformed string
}

// Points lists the variant points in v, a document decoded by encoding/json into any, in
// document order (object members by name).
func Points(v any) []Point {
	var out []Point
	walkPoints(v, "", &out)
	return out
}

func walkPoints(v any, ptr string, out *[]Point) {
	switch t := v.(type) {
	case map[string]any:
		exp, hasExp := t[PointExperiment]
		vars, hasVars := t[PointVariants]
		if hasExp || hasVars {
			p := Point{Pointer: ptr}
			name, ok := exp.(string)
			switch {
			case !hasExp:
				p.Malformed = PointVariants + " without " + PointExperiment
			case !hasVars:
				p.Malformed = PointExperiment + " without " + PointVariants
			case !ok || name == "":
				p.Malformed = PointExperiment + " is not an experiment id"
			}
			p.Experiment = name
			if m, ok := vars.(map[string]any); ok {
				for id, body := range m {
					if _, isObj := body.(map[string]any); !isObj && p.Malformed == "" {
						p.Malformed = PointVariants + "/" + id + " is not an object"
					}
					p.Variants = append(p.Variants, id)
				}
				sort.Strings(p.Variants)
			} else if hasVars && p.Malformed == "" {
				p.Malformed = PointVariants + " is not an object"
			}
			*out = append(*out, p)
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			walkPoints(t[k], ptr+"/"+escapePointer(k), out)
		}
	case []any:
		for i, e := range t {
			walkPoints(e, ptr+"/"+strconv.Itoa(i), out)
		}
	}
}

func escapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// Resolve returns v with every variant point replaced by what it is for a player whose variant
// in experiment e is variantOf(e) ("" when not enrolled). v is a document decoded by
// encoding/json into any; it is not modified. Points inside a variant's members are resolved
// too, after the replacement. A malformed point resolves as if it listed no variants.
func Resolve(v any, variantOf func(experiment string) string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			if k == PointExperiment || k == PointVariants {
				continue
			}
			out[k] = e
		}
		if name, ok := t[PointExperiment].(string); ok && name != "" && variantOf != nil {
			if vars, ok := t[PointVariants].(map[string]any); ok {
				if chosen := variantOf(name); chosen != "" {
					if body, ok := vars[chosen].(map[string]any); ok {
						for k, e := range body {
							out[k] = e
						}
					}
				}
			}
		}
		for k, e := range out {
			out[k] = Resolve(e, variantOf)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = Resolve(e, variantOf)
		}
		return out
	default:
		return v
	}
}

// VariantLookup returns the variantOf function Resolve takes for one player's assignments.
func VariantLookup(as []Assignment) func(string) string {
	m := make(map[string]string, len(as))
	for _, a := range as {
		m[a.Experiment] = a.Variant
	}
	return func(e string) string { return m[e] }
}

// ForbiddenPoint reports whether a variant point at pointer in namespace varies gacha rates or
// loot tables (§8), which no release may do, and if so why.
func ForbiddenPoint(namespace, pointer string) (reason string, forbiddenPoint bool) {
	if pointer == "" {
		return ForbiddenTarget(namespace)
	}
	return ForbiddenTarget(namespace + ":" + pointer)
}
