package attrs

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Type is the type of one declared attribute.
type Type string

// The attribute types. A field is a scalar: an integer, or a point in time. There is no text,
// boolean or nested type, because the economy's own operations (advance, bound, compare in order)
// only mean something for these two.
const (
	TypeInteger   Type = "integer"
	TypeTimestamp Type = "timestamp"
)

// The bounds a declaration must fit inside. They are checked once, at load.
const (
	// MaxFields is how many attributes an instance may declare.
	MaxFields = 16
	// MaxNameLength is the longest attribute name; the pattern below enforces it.
	MaxNameLength = 32
	// MaxDescriptionLength bounds a field's description. It is documentation for whoever reads
	// the rules document and reaches no log line, so the cap is generous.
	MaxDescriptionLength = 280
)

// namePattern is what an attribute name looks like: lower-case, starting with a letter. The names
// become JSON keys in a stored document and in requests, so they are kept plain.
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Spec is the JSON shape of one entry of `item_attrs` in the economy.rules document.
type Spec struct {
	Type        string `json:"type"`
	Min         *int64 `json:"min,omitempty"`
	Max         *int64 `json:"max,omitempty"`
	Description string `json:"description,omitempty"`
}

// Field is one declared attribute.
type Field struct {
	Name string
	Type Type
	// Min and Max are the bounds as declared; nil means "not declared". Use Lo and Hi for the
	// bounds a write is held to.
	Min         *int64
	Max         *int64
	Description string
}

// Lo is the lowest value a write may store. An integer that declares no min is held only to the
// sanity bound, -MaxValue.
func (f Field) Lo() int64 {
	if f.Min != nil {
		return *f.Min
	}
	return -MaxValue
}

// Hi is the highest value a write may store: the declared max, or the sanity bound MaxValue.
func (f Field) Hi() int64 {
	if f.Max != nil {
		return *f.Max
	}
	return MaxValue
}

// Schema is the set of attributes an instance has declared for its items. It is closed: a name
// that is not in it cannot be written. Read-only after construction and safe for concurrent use.
type Schema struct {
	fields map[string]Field
	names  []string
	// legacy marks the schema an instance gets when it declares none. Reads of it materialise an
	// integer that was never set as 0, which is what the service answered before attributes were
	// declarable; a declared schema reports only what a possession holds.
	legacy bool
}

// Default is the schema of an instance that declares no `item_attrs`: level and counter (integers,
// 0 to MaxValue) and available_at (a timestamp). It is exactly what this service accepted before
// the set became a declaration, so a deployment that never opts in is unchanged.
func Default() *Schema {
	zero, top := int64(0), int64(MaxValue)
	s := build([]Field{
		{Name: "level", Type: TypeInteger, Min: &zero, Max: &top},
		{Name: "counter", Type: TypeInteger, Min: &zero, Max: &top},
		{Name: "available_at", Type: TypeTimestamp},
	})
	s.legacy = true
	return s
}

func build(fields []Field) *Schema {
	s := &Schema{fields: make(map[string]Field, len(fields))}
	for _, f := range fields {
		s.fields[f.Name] = f
		s.names = append(s.names, f.Name)
	}
	sort.Strings(s.names)
	return s
}

// Declare validates the `item_attrs` object of a rules document into a Schema. It reports every
// problem it finds, each naming the field, and returns no schema when there is any. A nil map is
// "not declared" and yields Default; an empty, non-nil map is a declaration of no attributes, so
// the possessions of that instance carry none.
func Declare(decl map[string]Spec) (*Schema, []string) {
	if decl == nil {
		return Default(), nil
	}
	var problems []string
	if len(decl) > MaxFields {
		problems = append(problems, fmt.Sprintf("item_attrs declares %d fields; at most %d are allowed", len(decl), MaxFields))
	}
	names := make([]string, 0, len(decl))
	for name := range decl {
		names = append(names, name)
	}
	sort.Strings(names)

	var fields []Field
	for _, name := range names {
		spec := decl[name]
		where := fmt.Sprintf("item_attrs.%s", name)
		bad := false
		fail := func(format string, args ...any) {
			problems = append(problems, where+": "+fmt.Sprintf(format, args...))
			bad = true
		}
		if !namePattern.MatchString(name) {
			problems = append(problems, fmt.Sprintf("item_attrs: name %q is not 1-%d characters of [a-z][a-z0-9_]", name, MaxNameLength))
			continue
		}
		typ := Type(spec.Type)
		switch typ {
		case TypeInteger, TypeTimestamp:
		case "":
			fail("type is required (integer or timestamp)")
		default:
			fail("type %q is not integer or timestamp", spec.Type)
		}
		if typ == TypeTimestamp && (spec.Min != nil || spec.Max != nil) {
			fail("min and max apply to integer fields only")
		}
		if typ == TypeInteger {
			for label, v := range map[string]*int64{"min": spec.Min, "max": spec.Max} {
				if v != nil && (*v < -MaxValue || *v > MaxValue) {
					fail("%s %d is outside -%d to %d", label, *v, int64(MaxValue), int64(MaxValue))
				}
			}
			if spec.Min != nil && spec.Max != nil && *spec.Min > *spec.Max {
				fail("min %d is above max %d", *spec.Min, *spec.Max)
			}
		}
		if len(spec.Description) > MaxDescriptionLength {
			fail("description is longer than %d characters", MaxDescriptionLength)
		}
		if bad {
			continue
		}
		fields = append(fields, Field{Name: name, Type: typ, Min: spec.Min, Max: spec.Max, Description: spec.Description})
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return build(fields), nil
}

// Field returns one declared attribute.
func (s *Schema) Field(name string) (Field, bool) {
	if s == nil {
		s = defaultSchema
	}
	f, ok := s.fields[name]
	return f, ok
}

// Fields lists the declared attributes by name.
func (s *Schema) Fields() []Field {
	if s == nil {
		s = defaultSchema
	}
	out := make([]Field, 0, len(s.names))
	for _, n := range s.names {
		out = append(out, s.fields[n])
	}
	return out
}

// Names lists the declared attribute names, sorted.
func (s *Schema) Names() []string {
	if s == nil {
		s = defaultSchema
	}
	return append([]string(nil), s.names...)
}

// Present renders a possession's stored attributes for a reader. Everything held is returned,
// including a field the declaration no longer names: the declaration governs writes, not what a
// row already says. The result is never nil, so it renders as an object.
func (s *Schema) Present(a Attrs) Attrs {
	if s == nil {
		s = defaultSchema
	}
	out := make(Attrs, len(a)+len(s.names))
	for k, v := range a {
		out[k] = v
	}
	if s.legacy {
		for _, n := range s.names {
			if _, ok := out[n]; !ok && s.fields[n].Type == TypeInteger {
				out[n] = []byte("0")
			}
		}
	}
	return out
}

// listNames renders the declared names for an error message.
func (s *Schema) listNames() string {
	if len(s.names) == 0 {
		return "none are declared"
	}
	return "declared: " + strings.Join(s.names, ", ")
}

// defaultSchema is what a nil *Schema means, so a caller with no rules loaded behaves as an
// instance that declared nothing.
var defaultSchema = Default()
