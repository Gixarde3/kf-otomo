// Package schema is the operator's allow-list of gameplay events.
//
// design/29 says a platform service may not know a game's word. This service therefore knows no event
// name at all: the names, the properties each may carry and the type and bounds of each property are
// a JSON document the operator mounts (TELEMETRY_EVENT_SCHEMA_FILE). The mechanism is closed by
// default, which is the first of design/29's three: an event whose name is not declared is dropped and
// counted, and a property that is not declared for its event is dropped while the event survives.
//
// The document is validated as strictly as the traffic it filters. A schema that would let a prop
// carry an unbounded string, or an unbounded number of distinct values into a rollup table, is
// refused at start-up rather than discovered as a growing table.
package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
)

// Bounds on the document itself.
const (
	MaxEvents       = 256
	MaxPropsPerType = 8
	MaxEnumValues   = 32
	MaxStringLen    = 64
	maxSchemaBytes  = 256 << 10
)

var (
	// NamePattern is the spelling of an event name. It is exported because the ingest path applies
	// it to client input before it consults the schema.
	NamePattern = regexp.MustCompile(`^[a-z0-9_.]{1,64}$`)
	// PropPattern is the spelling of a property name.
	PropPattern = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	enumPattern = regexp.MustCompile(`^[a-z0-9_.-]{1,32}$`)
)

// Kind is a property's declared type.
type Kind string

const (
	KindEnum   Kind = "enum"
	KindInt    Kind = "int"
	KindFloat  Kind = "float"
	KindBool   Kind = "bool"
	KindString Kind = "string"
)

// Prop is one declared property.
type Prop struct {
	Type   Kind     `json:"type"`
	Values []string `json:"values,omitempty"` // enum
	Min    *float64 `json:"min,omitempty"`    // int, float
	Max    *float64 `json:"max,omitempty"`    // int, float; string: the length cap
}

// Event is one declared event.
type Event struct {
	Props map[string]Prop `json:"props,omitempty"`
}

// Schema is the validated allow-list. The zero value (and nil) allows nothing.
type Schema struct {
	Events map[string]Event `json:"events"`
}

// Empty is the schema that allows nothing.
func Empty() *Schema { return &Schema{Events: map[string]Event{}} }

// Load reads and validates the document at path. An empty path is the empty schema.
func Load(path string) (*Schema, error) {
	if path == "" {
		return Empty(), nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the event schema: %w", err)
	}
	return Parse(raw)
}

// Parse validates a schema document.
func Parse(raw []byte) (*Schema, error) {
	if len(raw) > maxSchemaBytes {
		return nil, fmt.Errorf("the event schema is larger than %d bytes", maxSchemaBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var s Schema
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("the event schema is not valid: %w", err)
	}
	if s.Events == nil {
		s.Events = map[string]Event{}
	}
	if len(s.Events) > MaxEvents {
		return nil, fmt.Errorf("the event schema declares %d events, at most %d", len(s.Events), MaxEvents)
	}
	var problems []error
	for name, ev := range s.Events {
		if !NamePattern.MatchString(name) {
			problems = append(problems, fmt.Errorf("event name %q must match %s", name, NamePattern))
			continue
		}
		if len(ev.Props) > MaxPropsPerType {
			problems = append(problems, fmt.Errorf("event %q declares %d props, at most %d", name, len(ev.Props), MaxPropsPerType))
		}
		for pname, p := range ev.Props {
			if !PropPattern.MatchString(pname) {
				problems = append(problems, fmt.Errorf("event %q: prop name %q must match %s", name, pname, PropPattern))
				continue
			}
			if err := p.validate(); err != nil {
				problems = append(problems, fmt.Errorf("event %q prop %q: %w", name, pname, err))
			}
		}
	}
	if len(problems) > 0 {
		sort.Slice(problems, func(i, j int) bool { return problems[i].Error() < problems[j].Error() })
		return nil, errors.Join(problems...)
	}
	return &s, nil
}

func (p Prop) validate() error {
	switch p.Type {
	case KindEnum:
		if len(p.Values) == 0 || len(p.Values) > MaxEnumValues {
			return fmt.Errorf("an enum needs 1 to %d values", MaxEnumValues)
		}
		seen := map[string]bool{}
		for _, v := range p.Values {
			if !enumPattern.MatchString(v) {
				return fmt.Errorf("enum value %q must match %s", v, enumPattern)
			}
			if seen[v] {
				return fmt.Errorf("enum value %q is listed twice", v)
			}
			seen[v] = true
		}
	case KindInt, KindFloat:
		if p.Min == nil || p.Max == nil {
			return errors.New("a number needs min and max: an unbounded number is an unbounded rollup")
		}
		if math.IsNaN(*p.Min) || math.IsNaN(*p.Max) || *p.Min > *p.Max {
			return errors.New("min must not exceed max")
		}
	case KindBool:
	case KindString:
		if p.Max == nil || *p.Max < 1 || *p.Max > MaxStringLen {
			return fmt.Errorf("a string needs max between 1 and %d", MaxStringLen)
		}
	default:
		return fmt.Errorf("unknown type %q (enum, int, float, bool or string)", p.Type)
	}
	return nil
}

// Allowed reports whether name is a declared event.
func (s *Schema) Allowed(name string) bool {
	if s == nil {
		return false
	}
	_, ok := s.Events[name]
	return ok
}

// Value is one property that passed validation. Exactly one of the typed fields is meaningful, by Kind.
type Value struct {
	Kind Kind
	Enum string  // KindEnum and KindBool ("true"/"false") and KindString (not stored)
	Num  float64 // KindInt, KindFloat
}

// Filter validates raw props against the event's declaration and returns the survivors. A prop
// that is undeclared, of the wrong JSON type, out of bounds or not an allowed enum value is dropped;
// dropped counts them. The event itself is the caller's to keep or not.
func (s *Schema) Filter(name string, raw map[string]json.RawMessage) (kept map[string]Value, dropped int) {
	kept = map[string]Value{}
	if s == nil {
		return kept, len(raw)
	}
	ev, ok := s.Events[name]
	if !ok {
		return kept, len(raw)
	}
	for k, rv := range raw {
		decl, ok := ev.Props[k]
		if !ok {
			dropped++
			continue
		}
		v, ok := decl.check(rv)
		if !ok {
			dropped++
			continue
		}
		kept[k] = v
	}
	return kept, dropped
}

func (p Prop) check(rv json.RawMessage) (Value, bool) {
	rv = bytes.TrimSpace(rv)
	if len(rv) == 0 {
		return Value{}, false
	}
	switch p.Type {
	case KindBool:
		switch string(rv) {
		case "true":
			return Value{Kind: KindBool, Enum: "true"}, true
		case "false":
			return Value{Kind: KindBool, Enum: "false"}, true
		}
	case KindInt, KindFloat:
		var f float64
		if rv[0] == '"' || rv[0] == 't' || rv[0] == 'f' || rv[0] == 'n' || rv[0] == '{' || rv[0] == '[' {
			return Value{}, false
		}
		if err := json.Unmarshal(rv, &f); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return Value{}, false
		}
		if p.Type == KindInt && f != math.Trunc(f) {
			return Value{}, false
		}
		if f < *p.Min || f > *p.Max {
			return Value{}, false
		}
		return Value{Kind: p.Type, Num: f}, true
	case KindEnum, KindString:
		if rv[0] != '"' {
			return Value{}, false
		}
		var str string
		if err := json.Unmarshal(rv, &str); err != nil {
			return Value{}, false
		}
		if p.Type == KindString {
			if len(str) > int(*p.Max) || !noControl(str) {
				return Value{}, false
			}
			return Value{Kind: KindString, Enum: str}, true
		}
		for _, v := range p.Values {
			if v == str {
				return Value{Kind: KindEnum, Enum: str}, true
			}
		}
	}
	return Value{}, false
}

func noControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
