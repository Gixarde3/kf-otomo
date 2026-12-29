package rules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Facts and conditions: the trigger a track listens to and the predicate it applies.
//
// A fact is what a game server reports ("match.ended" with won, mode and score). Its fields are
// declared by the instance and typed, and the declaration is closed: a fact nobody declared cannot
// be reported and a field nobody declared cannot be sent, so a typo is a refusal at load or at the
// wire rather than a column that silently reads zero for ever. This is the same closed-by-default
// rule the entitlement kind, the rank rule type and the ext declarations follow.
//
// A track may name a fact with `on`, gate it with `when` and say what one matching report adds with
// `measure`. A counter track (`counter: "battle.win"`) is sugar over the same machinery: it listens
// to `counter.battle.win.advanced` and measures `sum("value")`, which is exactly what a counter is.

// FieldType is the type of one declared fact field.
type FieldType string

// The field types a fact may declare. There is deliberately no array or object type: a field is a
// scalar, because a condition compares scalars and a measure accumulates one of them.
const (
	FieldBoolean   FieldType = "boolean"
	FieldText      FieldType = "text"
	FieldInteger   FieldType = "integer"
	FieldNumber    FieldType = "number"
	FieldTimestamp FieldType = "timestamp"
)

// The refusals a fact report can raise. They are sentinels so the API layer can map them onto one
// status each without inventing a case the store does not raise.
var (
	// ErrUnknownFact: a report naming a fact the rules document does not declare.
	ErrUnknownFact = errors.New("unknown fact")
	// ErrUnknownFactField: a report carrying a field the fact does not declare.
	ErrUnknownFactField = errors.New("unknown fact field")
	// ErrMissingFactField: a report omitting a field the fact declares. The schema is closed in
	// both directions, so a condition never has to guess what an absent value means.
	ErrMissingFactField = errors.New("missing fact field")
	// ErrInvalidFactField: a field whose JSON value is not the declared type.
	ErrInvalidFactField = errors.New("invalid fact field")
)

// The condition grammar's operators. `eq|neq` compare equality, `lt|lte|gt|gte` order numbers and
// timestamps, `in` tests membership and `contains` is a substring test on text.
const (
	opEq       = "eq"
	opNeq      = "neq"
	opLt       = "lt"
	opLte      = "lte"
	opGt       = "gt"
	opGte      = "gte"
	opIn       = "in"
	opContains = "contains"
)

// conditionOps lists the operators in the order errors report them.
var conditionOps = []string{opEq, opNeq, opLt, opLte, opGt, opGte, opIn, opContains}

// The budgets a condition must fit inside. They are compile-time facts about a document, checked
// once at load, and they bound the work one report can ask of the evaluator: a condition cannot
// become a program.
const (
	maxConditionDepth  = 8
	maxConditionLeaves = 32
)

// Fact is a declared fact: its name and the fields a report must carry.
type Fact struct {
	Name   string
	Fields map[string]FieldType
}

// FieldTypeOf returns the declared type of one field.
func (f Fact) FieldTypeOf(name string) (FieldType, bool) {
	t, ok := f.Fields[name]
	return t, ok
}

// FieldsInOrder lists the field names sorted, so an error names them predictably.
func (f Fact) FieldsInOrder() []string {
	out := make([]string, 0, len(f.Fields))
	for name := range f.Fields {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// factDocument is the JSON shape of one entry in a tasks document's `facts` map.
type factDocument struct {
	Fields map[string]FieldType `json:"fields"`
}

// Measure says what one matching report contributes to a track's value.
type Measure struct {
	// Count contributes the fixed number (currently only 1) per matching fact.
	Count *int64 `json:"count,omitempty"`
	// Sum adds a numeric field of the fact.
	Sum *string `json:"sum,omitempty"`
	// Max keeps the largest value of a numeric field seen in the period.
	Max *string `json:"max,omitempty"`
	// Streak counts consecutive successes: each matching report either continues the run (+1),
	// resets it (back to 0), or leaves it as it is. The run's peak is kept beside it, and a step is
	// measured against the peak.
	Streak *StreakMeasure `json:"streak,omitempty"`
	// Expr is a CEL formula over the fact that answers an int: what one matching report adds
	// (expr.go). A negative answer refuses the report, as a negative sum does.
	Expr *Expr `json:"expr,omitempty"`
}

// StreakMeasure is the two conditions a streak is decided by, both over the fact's fields and both
// in the same grammar as a track's `when`. Both are required: a streak that names no way to end is
// a count, and one that names no way to continue never starts.
type StreakMeasure struct {
	Continue *Condition `json:"continue"`
	Reset    *Condition `json:"reset"`
}

// The three things one report can do to a streak.
const (
	// StreakUnchanged: neither condition held.
	StreakUnchanged = iota
	// StreakContinue: the run grows by one.
	StreakContinue
	// StreakReset: the run falls to zero.
	StreakReset
)

// Step decides what one report does to a streak. Continue is tried first, so a report that meets
// both conditions continues the run: a document that overlaps them has said which one it prefers.
func (m StreakMeasure) Step(values Values) int {
	switch {
	case m.Continue.Match(values):
		return StreakContinue
	case m.Reset.Match(values):
		return StreakReset
	default:
		return StreakUnchanged
	}
}

// Kind names the measure that is set: "count", "sum", "max" or "" when none is.
func (m Measure) Kind() string {
	switch {
	case m.Count != nil:
		return "count"
	case m.Sum != nil:
		return "sum"
	case m.Max != nil:
		return "max"
	case m.Streak != nil:
		return "streak"
	case m.Expr != nil:
		return "expr"
	default:
		return ""
	}
}

// Field returns the fact field a sum or max measure reads, or "" for a count.
func (m Measure) Field() string {
	switch {
	case m.Sum != nil:
		return *m.Sum
	case m.Max != nil:
		return *m.Max
	default:
		return ""
	}
}

// Contribution returns what one matching report adds to the track's value. A max measure answers
// the field itself; the accumulator decides whether it replaces the stored value.
func (m Measure) Contribution(values Values) (int64, error) {
	switch {
	case m.Count != nil:
		return *m.Count, nil
	case m.Sum != nil:
		v, ok := values[*m.Sum]
		if !ok {
			return 0, fmt.Errorf("%w: the fact has no %q", ErrMissingFactField, *m.Sum)
		}
		return v.Int, nil
	case m.Max != nil:
		v, ok := values[*m.Max]
		if !ok {
			return 0, fmt.Errorf("%w: the fact has no %q", ErrMissingFactField, *m.Max)
		}
		return v.Int, nil
	case m.Streak != nil:
		return 0, errors.New("a streak measure has no contribution; it steps the run (StreakMeasure.Step)")
	case m.Expr != nil:
		n, err := m.Expr.Int(values)
		if err != nil {
			return 0, fmt.Errorf("%w: %w", ErrInvalidFactField, err)
		}
		return n, nil
	default:
		return 0, errors.New("the measure names none of count, sum, max, streak or expr")
	}
}

// Value is one decoded fact field: the type it was declared as and the value in that type.
type Value struct {
	Type FieldType
	Bool bool
	Text string
	Int  int64
	Num  float64
	Time time.Time
}

// Values is one report's decoded fields, keyed by field name.
type Values map[string]Value

// Condition is one node of the total JSON AST a `when` is.
//
// The document writes a combinator as {"all": [...]}, {"any": [...]} or {"not": {...}}, and a leaf
// as {"field": "mode", "eq": "flag"} — the operator is the key, not a value, so there is nothing to
// parse and nothing to inject. Exactly one of the four forms is present in a validated node.
type Condition struct {
	All []Condition
	Any []Condition
	Not *Condition
	// Expr is a CEL condition over the fact (expr.go): {"expr": "fact.kills + fact.assists >= 10"}.
	Expr    *Expr
	Field   string
	Op      string
	Literal any
}

// UnmarshalJSON reads one condition node strictly: a malformed node, an unknown member, a node
// naming two combinators or two operators is refused here, at load.
func (c *Condition) UnmarshalJSON(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var members map[string]json.RawMessage
	if err := dec.Decode(&members); err != nil {
		return fmt.Errorf("condition: %w", err)
	}
	if len(members) == 0 {
		return errors.New("condition is an empty object")
	}
	if raw, ok := members["expr"]; ok {
		if len(members) != 1 {
			return errors.New("condition with \"expr\" carries another member; an expression is the whole condition")
		}
		*c = Condition{Expr: &Expr{}}
		return json.Unmarshal(raw, c.Expr)
	}

	// Combinators carry exactly one member, so a node cannot mean two things at once.
	var combinators []string
	for _, name := range []string{"all", "any", "not"} {
		if _, ok := members[name]; ok {
			combinators = append(combinators, name)
		}
	}
	if len(combinators) > 0 {
		if len(combinators) > 1 {
			return fmt.Errorf("condition combines %s", strings.Join(combinators, " and "))
		}
		if len(members) != 1 {
			return fmt.Errorf("condition with %q carries another member", combinators[0])
		}
		*c = Condition{}
		switch combinators[0] {
		case "all":
			if err := json.Unmarshal(members["all"], &c.All); err != nil {
				return fmt.Errorf("condition all: %w", err)
			}
		case "any":
			if err := json.Unmarshal(members["any"], &c.Any); err != nil {
				return fmt.Errorf("condition any: %w", err)
			}
		case "not":
			var inner Condition
			if err := json.Unmarshal(members["not"], &inner); err != nil {
				return fmt.Errorf("condition not: %w", err)
			}
			c.Not = &inner
		}
		return nil
	}

	rawField, ok := members["field"]
	if !ok {
		return errors.New("condition names neither all, any, not, expr nor field")
	}
	*c = Condition{}
	if err := json.Unmarshal(rawField, &c.Field); err != nil {
		return fmt.Errorf("condition field: %w", err)
	}
	var operators []string
	for _, op := range conditionOps {
		raw, ok := members[op]
		if !ok {
			continue
		}
		operators = append(operators, op)
		literal, err := decodeLiteral(raw)
		if err != nil {
			return fmt.Errorf("condition %s: %w", op, err)
		}
		c.Op, c.Literal = op, literal
	}
	if len(operators) == 0 {
		return fmt.Errorf("condition on field %q names no comparison (%s)", c.Field, strings.Join(conditionOps, ", "))
	}
	if len(operators) > 1 {
		return fmt.Errorf("condition on field %q names %s", c.Field, strings.Join(operators, " and "))
	}
	for name := range members {
		if name == "field" {
			continue
		}
		known := false
		for _, op := range conditionOps {
			if name == op {
				known = true
			}
		}
		if !known {
			return fmt.Errorf("condition carries unknown member %q", name)
		}
	}
	return nil
}

// decodeLiteral reads one comparison literal, keeping numbers exact until validation decides
// whether they are an integer, a number or not a number at all.
func decodeLiteral(raw json.RawMessage) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// Match evaluates the condition against one report's fields. It is total: a field the fact's schema
// does not declare cannot appear in a loaded condition, and a field absent from the report answers
// false rather than panicking.
func (c *Condition) Match(values Values) bool {
	if c == nil {
		return true
	}
	switch {
	case c.All != nil:
		for i := range c.All {
			if !c.All[i].Match(values) {
				return false
			}
		}
		return true
	case c.Any != nil:
		for i := range c.Any {
			if c.Any[i].Match(values) {
				return true
			}
		}
		return false
	case c.Not != nil:
		return !c.Not.Match(values)
	case c.Expr != nil:
		return c.Expr.Bool(values)
	default:
		v, ok := values[c.Field]
		if !ok {
			return false
		}
		return compare(v, c.Op, c.Literal)
	}
}

// compare applies one operator to one typed value and its load-validated literal.
func compare(v Value, op string, lit any) bool {
	switch v.Type {
	case FieldBoolean:
		want, ok := lit.(bool)
		if !ok {
			return false
		}
		if op == opNeq {
			return v.Bool != want
		}
		return v.Bool == want

	case FieldText:
		want, ok := textLiteral(lit)
		if !ok {
			return false
		}
		switch op {
		case opEq:
			return v.Text == want
		case opNeq:
			return v.Text != want
		case opContains:
			return strings.Contains(v.Text, want)
		case opIn:
			return anyIn(lit, func(el any) bool {
				got, ok := textLiteral(el)
				return ok && got == want
			})
		}
		return false

	case FieldInteger:
		switch op {
		case opIn:
			return anyIn(lit, func(el any) bool {
				got, ok := intLiteral(el)
				return ok && got == v.Int
			})
		}
		want, ok := intLiteral(lit)
		if !ok {
			return false
		}
		return orderInt(v.Int, op, want)

	case FieldNumber:
		switch op {
		case opIn:
			return anyIn(lit, func(el any) bool {
				got, ok := numberLiteral(el)
				return ok && got == v.Num
			})
		}
		want, ok := numberLiteral(lit)
		if !ok {
			return false
		}
		return orderNumber(v.Num, op, want)

	case FieldTimestamp:
		switch op {
		case opIn:
			return anyIn(lit, func(el any) bool {
				got, ok := timeLiteral(el)
				return ok && got.Equal(v.Time)
			})
		}
		want, ok := timeLiteral(lit)
		if !ok {
			return false
		}
		switch op {
		case opEq:
			return v.Time.Equal(want)
		case opNeq:
			return !v.Time.Equal(want)
		case opLt:
			return v.Time.Before(want)
		case opLte:
			return v.Time.Before(want) || v.Time.Equal(want)
		case opGt:
			return v.Time.After(want)
		case opGte:
			return v.Time.After(want) || v.Time.Equal(want)
		}
		return false
	}
	return false
}

// anyIn walks an `in` literal, which validation has already made an array.
func anyIn(lit any, matches func(any) bool) bool {
	arr, ok := lit.([]any)
	if !ok {
		return false
	}
	for _, el := range arr {
		if matches(el) {
			return true
		}
	}
	return false
}

func orderInt(got int64, op string, want int64) bool {
	switch op {
	case opEq:
		return got == want
	case opNeq:
		return got != want
	case opLt:
		return got < want
	case opLte:
		return got <= want
	case opGt:
		return got > want
	case opGte:
		return got >= want
	}
	return false
}

func orderNumber(got float64, op string, want float64) bool {
	switch op {
	case opEq:
		return got == want
	case opNeq:
		return got != want
	case opLt:
		return got < want
	case opLte:
		return got <= want
	case opGt:
		return got > want
	case opGte:
		return got >= want
	}
	return false
}

func intLiteral(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

func numberLiteral(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

func textLiteral(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func timeLiteral(v any) (time.Time, bool) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}

// loadFactsDocument validates the `facts` member of a tasks document into the set.
func (s *Set) loadFactsDocument(doc map[string]factDocument) []string {
	var problems []string
	for name, decl := range doc {
		if !validName(name, maxNameLength) {
			problems = append(problems, fmt.Sprintf("fact %q is not 1-%d characters of [a-z0-9._:-]", name, maxNameLength))
			continue
		}
		if _, dup := s.facts[name]; dup {
			problems = append(problems, fmt.Sprintf("fact %q is declared twice", name))
			continue
		}
		fields := make(map[string]FieldType, len(decl.Fields))
		bad := false
		for field, typ := range decl.Fields {
			if !validName(field, maxNameLength) {
				problems = append(problems, fmt.Sprintf("fact %q field %q is not 1-%d characters of [a-z0-9._:-]", name, field, maxNameLength))
				bad = true
				continue
			}
			switch typ {
			case FieldBoolean, FieldText, FieldInteger, FieldNumber, FieldTimestamp:
			default:
				problems = append(problems, fmt.Sprintf("fact %q field %q has type %q; want one of %s, %s, %s, %s, %s",
					name, field, typ, FieldBoolean, FieldText, FieldInteger, FieldNumber, FieldTimestamp))
				bad = true
				continue
			}
			fields[field] = typ
		}
		if bad {
			continue
		}
		s.facts[name] = Fact{Name: name, Fields: fields}
		s.factIDs = append(s.factIDs, name)
	}
	sort.Strings(s.factIDs)
	return problems
}

// Fact returns the declared fact called name.
//
// A counter is the one implicit fact: `counter.<name>.advanced` always has the single integer field
// `value`, for every counter a track declares. That is what lets /progress stay a route and still be
// sugar over the fact path — an existing document needs no `facts` member to keep working.
func (s *Set) Fact(name string) (Fact, bool) {
	if s == nil {
		return Fact{}, false
	}
	if f, ok := s.facts[name]; ok {
		return Fact{Name: f.Name, Fields: copyFieldTypes(f.Fields)}, true
	}
	if counter, ok := counterFactCounter(name); ok && s.counterFacts[counter] {
		return Fact{Name: name, Fields: map[string]FieldType{"value": FieldInteger}}, true
	}
	return Fact{}, false
}

// Facts lists the declared facts, sorted.
func (s *Set) Facts() []Fact {
	if s == nil {
		return nil
	}
	out := make([]Fact, 0, len(s.factIDs))
	for _, id := range s.factIDs {
		out = append(out, Fact{Name: id, Fields: copyFieldTypes(s.facts[id].Fields)})
	}
	return out
}

// FactNames lists the declared fact names, sorted, for a refusal that tells the caller what it could
// have named.
func (s *Set) FactNames() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.factIDs...)
}

// counterFactCounter splits `counter.<name>.advanced` into <name>.
func counterFactCounter(fact string) (string, bool) {
	const prefix, suffix = "counter.", ".advanced"
	if !strings.HasPrefix(fact, prefix) || !strings.HasSuffix(fact, suffix) {
		return "", false
	}
	name := strings.TrimSuffix(strings.TrimPrefix(fact, prefix), suffix)
	if name == "" {
		return "", false
	}
	return name, true
}

// CounterFact names the fact a counter report emits.
func CounterFact(counter string) string { return "counter." + counter + ".advanced" }

// ValidateFact decodes and checks one report's fields against a fact's declared schema.
//
// The schema is closed both ways: a field it does not declare is refused, and a field it declares
// must be present and have the declared type. That makes every condition total at report time and a
// typo in a reporter a 400 rather than a value nobody reads.
func (s *Set) ValidateFact(name string, fields map[string]json.RawMessage) (Values, error) {
	fact, ok := s.Fact(name)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownFact, name)
	}
	for field := range fields {
		if _, declared := fact.Fields[field]; !declared {
			return nil, fmt.Errorf("%w: %s.%s", ErrUnknownFactField, name, field)
		}
	}
	out := make(Values, len(fact.Fields))
	for _, field := range fact.FieldsInOrder() {
		raw, present := fields[field]
		if !present {
			return nil, fmt.Errorf("%w: %s.%s", ErrMissingFactField, name, field)
		}
		v, err := parseValue(fact.Fields[field], raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %s.%s %v", ErrInvalidFactField, name, field, err)
		}
		out[field] = v
	}
	return out, nil
}

// parseValue decodes one field into its declared type.
func parseValue(ft FieldType, raw json.RawMessage) (Value, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var lit any
	if err := dec.Decode(&lit); err != nil {
		return Value{}, fmt.Errorf("is not valid JSON: %v", err)
	}
	v := Value{Type: ft}
	switch ft {
	case FieldBoolean:
		b, ok := lit.(bool)
		if !ok {
			return Value{}, errors.New("is not a boolean")
		}
		v.Bool = b
	case FieldText:
		s, ok := lit.(string)
		if !ok {
			return Value{}, errors.New("is not a string")
		}
		v.Text = s
	case FieldInteger:
		i, ok := intLiteral(lit)
		if !ok {
			return Value{}, errors.New("is not an integer")
		}
		v.Int = i
	case FieldNumber:
		f, ok := numberLiteral(lit)
		if !ok {
			return Value{}, errors.New("is not a number")
		}
		v.Num = f
	case FieldTimestamp:
		t, ok := timeLiteral(lit)
		if !ok {
			return Value{}, errors.New("is not an RFC 3339 timestamp")
		}
		v.Time = t
	default:
		return Value{}, fmt.Errorf("has unknown type %q", ft)
	}
	return v, nil
}

// validateCondition checks one `when` against the fact's schema: every field declared, every literal
// of that field's type, and the whole tree inside the depth and leaf budgets.
func validateCondition(c Condition, fact Fact, where string) []string {
	leaves := 0
	return validateConditionNode(c, fact, where, 1, &leaves)
}

func validateConditionNode(c Condition, fact Fact, where string, depth int, leaves *int) []string {
	if depth > maxConditionDepth {
		return []string{fmt.Sprintf("%s nests deeper than %d levels", where, maxConditionDepth)}
	}
	var problems []string
	switch {
	case c.All != nil:
		if len(c.All) == 0 {
			return []string{fmt.Sprintf("%s has an empty all", where)}
		}
		for i := range c.All {
			problems = append(problems, validateConditionNode(c.All[i], fact, fmt.Sprintf("%s.all[%d]", where, i), depth+1, leaves)...)
		}
	case c.Any != nil:
		if len(c.Any) == 0 {
			return []string{fmt.Sprintf("%s has an empty any", where)}
		}
		for i := range c.Any {
			problems = append(problems, validateConditionNode(c.Any[i], fact, fmt.Sprintf("%s.any[%d]", where, i), depth+1, leaves)...)
		}
	case c.Not != nil:
		problems = append(problems, validateConditionNode(*c.Not, fact, where+".not", depth+1, leaves)...)
	case c.Expr != nil:
		*leaves = *leaves + 1
		if *leaves > maxConditionLeaves {
			return []string{fmt.Sprintf("%s has more than %d leaves", where, maxConditionLeaves)}
		}
		problems = append(problems, c.Expr.compileFor(fact, exprBool, where+".expr")...)
	default:
		*leaves = *leaves + 1
		if *leaves > maxConditionLeaves {
			return []string{fmt.Sprintf("%s has more than %d leaves", where, maxConditionLeaves)}
		}
		ft, ok := fact.Fields[c.Field]
		if c.Field == "" || !ok {
			return []string{fmt.Sprintf("%s names field %q, which fact %q does not declare", where, c.Field, fact.Name)}
		}
		if problem := literalProblem(ft, c.Op, c.Literal); problem != "" {
			problems = append(problems, fmt.Sprintf("%s %s", where, problem))
		}
	}
	return problems
}

// literalProblem reports why a comparison's literal does not fit its field, or "".
func literalProblem(ft FieldType, op string, lit any) string {
	switch op {
	case opContains:
		if ft != FieldText {
			return fmt.Sprintf("contains %s field; contains is only for text", ft)
		}
		if _, ok := textLiteral(lit); !ok {
			return "compares a text field with a non-string literal"
		}
		return ""
	case opLt, opLte, opGt, opGte:
		switch ft {
		case FieldInteger, FieldNumber, FieldTimestamp:
		default:
			return fmt.Sprintf("orders %s field; only integer, number and timestamp fields can be ordered", ft)
		}
	}
	if op == opIn {
		arr, ok := lit.([]any)
		if !ok {
			return "uses in with a literal that is not an array"
		}
		if len(arr) == 0 {
			return "uses in with an empty array"
		}
		for _, el := range arr {
			if !matchesType(ft, el) {
				return fmt.Sprintf("compares %s field with an element that is not %s", ft, ft)
			}
		}
		return ""
	}
	if !matchesType(ft, lit) {
		return fmt.Sprintf("compares %s field with a literal that is not %s", ft, ft)
	}
	return ""
}

// matchesType reports whether a decoded JSON literal is of the field's type.
func matchesType(ft FieldType, lit any) bool {
	switch ft {
	case FieldBoolean:
		_, ok := lit.(bool)
		return ok
	case FieldText:
		_, ok := lit.(string)
		return ok
	case FieldInteger:
		_, ok := intLiteral(lit)
		return ok
	case FieldNumber:
		_, ok := numberLiteral(lit)
		return ok
	case FieldTimestamp:
		_, ok := timeLiteral(lit)
		return ok
	}
	return false
}

// copyFieldTypes returns a copy so a caller cannot change the rule set through a returned Fact.
func copyFieldTypes(in map[string]FieldType) map[string]FieldType {
	out := make(map[string]FieldType, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ptrInt64 and ptrString build the pointers a normalised track's measure needs.
func ptrInt64(n int64) *int64    { return &n }
func ptrString(s string) *string { return &s }
