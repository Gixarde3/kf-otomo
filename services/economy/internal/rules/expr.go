package rules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
)

// Expressions: CEL conditions and formulas inside the rules documents (design/44 §2).
//
// The JSON condition grammar (facts.go) stays the default and the cheapest thing to read. An
// expression is for what the grammar cannot say: arithmetic across fields ("kills + assists >= 10"),
// a time of day ("now.getHours('UTC') < 6"), a formula that turns a report into a track's
// contribution ("fact.score / 100"). It is written where a condition or a measure is:
//
//	"when":    {"expr": "fact.won && fact.score > 1000"}
//	"measure": {"expr": "fact.kills * 2 + fact.assists"}
//
// Every expression is compiled when the document is loaded, against a typed environment built from
// the declared fact, so a typo, a field the fact does not declare, a type mismatch or an expression
// that answers the wrong type is a refused release with a message naming where it is. The compiled
// program is also costed (cel-go's static cost estimate) and refused over MaxExprCost, so no
// published document can ask the evaluator for unbounded work. At evaluation the same budget is a
// hard runtime limit, and a wall-clock timeout (ExprTimeout) stops anything the estimate missed.
//
// The environment (what an expression can name):
//
//	fact.<field>  each declared field of the fact, in its declared type: boolean -> bool,
//	              text -> string, integer -> int, number -> double, timestamp -> google.protobuf.Timestamp
//	player.id     the reporting player's id, a string
//	now           the time the service evaluates the report, a timestamp
//
// A field whose name is not a CEL identifier (it holds ':' or '-') cannot be named by an
// expression; the JSON grammar still reaches it. There are no functions beyond CEL's standard
// library: no I/O, no randomness, no clock other than `now`.

// Expression budgets. They are part of the documents' contract: raising one is a release note.
const (
	// MaxExprLength bounds an expression's source, in bytes.
	MaxExprLength = 1024
	// MaxExprCost is the largest static cost estimate (cel-go cost units) an expression may have,
	// and the runtime cost limit it is evaluated under.
	MaxExprCost = 10_000
	// ExprTimeout bounds one evaluation's wall-clock time.
	ExprTimeout = 5 * time.Millisecond
	// exprTextSize is the size the cost estimate assumes for a text field. A longer value is
	// still bounded at runtime by MaxExprCost.
	exprTextSize = 256
)

// The reserved keys that carry the evaluation context in a Values map. They start with a NUL byte,
// which no declared field name can (validName), so a fact cannot shadow them.
const (
	valuesPlayerKey = "\x00player.id"
	valuesNowKey    = "\x00now"
)

// WithContext returns a copy of v carrying who reported it and when it is evaluated, which an
// expression reads as player.id and now. The JSON grammar never sees these keys.
func (v Values) WithContext(playerID string, now time.Time) Values {
	out := make(Values, len(v)+2)
	for k, val := range v {
		out[k] = val
	}
	out[valuesPlayerKey] = Value{Type: FieldText, Text: playerID}
	out[valuesNowKey] = Value{Type: FieldTimestamp, Time: now}
	return out
}

// exprKind is what an expression must answer.
type exprKind int

const (
	exprBool exprKind = iota // a condition
	exprInt                  // a formula
)

func (k exprKind) String() string {
	if k == exprInt {
		return "int"
	}
	return "bool"
}

// Expr is one CEL expression in a document. It is written as a JSON string; the compiled program is
// attached when the document is validated, and copies of the Expr share it.
type Expr struct {
	Source string
	prog   *exprProgram
}

type exprProgram struct {
	prg    cel.Program
	fields map[string]FieldType
	cost   uint64
}

// UnmarshalJSON reads the expression's source.
func (e *Expr) UnmarshalJSON(body []byte) error {
	var s string
	if err := json.Unmarshal(body, &s); err != nil {
		return errors.New("expr must be a string")
	}
	*e = Expr{Source: s}
	return nil
}

// MarshalJSON writes the source back.
func (e Expr) MarshalJSON() ([]byte, error) { return json.Marshal(e.Source) }

// Compiled reports whether the expression has been compiled (it has, in every loaded Set).
func (e *Expr) Compiled() bool { return e != nil && e.prog != nil }

// Cost is the expression's static cost estimate (its maximum), 0 before it is compiled.
func (e *Expr) Cost() uint64 {
	if e == nil || e.prog == nil {
		return 0
	}
	return e.prog.cost
}

// celIdent reports whether name can be one segment of a CEL qualified name.
func celIdent(name string) bool {
	if name == "" {
		return false
	}
	for i, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return !celReserved[name]
}

// celReserved are CEL's reserved words, which cannot be identifiers.
var celReserved = map[string]bool{
	"true": true, "false": true, "null": true, "in": true, "as": true, "break": true, "const": true,
	"continue": true, "else": true, "for": true, "function": true, "if": true, "import": true,
	"let": true, "loop": true, "package": true, "namespace": true, "return": true, "var": true,
	"void": true, "while": true,
}

// celFieldName is the qualified variable a fact field is declared as, or "" when the field's name
// cannot be written in CEL. A dotted field name ("stats.kills") is a qualified name of its own.
func celFieldName(field string) string {
	for _, seg := range strings.Split(field, ".") {
		if !celIdent(seg) {
			return ""
		}
	}
	return "fact." + field
}

func celType(ft FieldType) *cel.Type {
	switch ft {
	case FieldBoolean:
		return cel.BoolType
	case FieldText:
		return cel.StringType
	case FieldInteger:
		return cel.IntType
	case FieldNumber:
		return cel.DoubleType
	case FieldTimestamp:
		return cel.TimestampType
	}
	return cel.DynType
}

// factEnv builds the typed environment for expressions over one fact.
func factEnv(fact Fact) (*cel.Env, map[string]FieldType, error) {
	opts := []cel.EnvOption{
		cel.Variable("player.id", cel.StringType),
		cel.Variable("now", cel.TimestampType),
	}
	fields := map[string]FieldType{}
	names := fact.FieldsInOrder()
	for _, name := range names {
		qualified := celFieldName(name)
		if qualified == "" {
			continue
		}
		ft := fact.Fields[name]
		fields[name] = ft
		opts = append(opts, cel.Variable(qualified, celType(ft)))
	}
	env, err := cel.NewEnv(opts...)
	return env, fields, err
}

// sizeEstimator gives the cost estimate a size for the variables CEL cannot size itself: the
// strings (player.id and text fields).
type sizeEstimator struct{}

func (sizeEstimator) EstimateSize(element checker.AstNode) *checker.SizeEstimate {
	if element.Type() != nil && element.Type().Kind() == types.StringKind {
		return &checker.SizeEstimate{Min: 0, Max: exprTextSize}
	}
	return nil
}

func (sizeEstimator) EstimateCallCost(string, string, *checker.AstNode, []checker.AstNode) *checker.CallEstimate {
	return nil
}

// compileExpr compiles src against env, checks it answers want and fits the cost budget, and
// returns the program. The error is a sentence about the expression, without a location prefix.
func compileExpr(env *cel.Env, src string, want exprKind) (cel.Program, uint64, error) {
	if strings.TrimSpace(src) == "" {
		return nil, 0, errors.New("expr is empty")
	}
	if len(src) > MaxExprLength {
		return nil, 0, fmt.Errorf("expr is %d bytes; at most %d", len(src), MaxExprLength)
	}
	ast, iss := env.Compile(src)
	if iss != nil && iss.Err() != nil {
		return nil, 0, fmt.Errorf("expr %q does not compile: %s", src, oneLine(iss.Err().Error()))
	}
	wantType := cel.BoolType
	if want == exprInt {
		wantType = cel.IntType
	}
	if !ast.OutputType().IsExactType(wantType) {
		return nil, 0, fmt.Errorf("expr %q answers %s; it must answer %s", src, ast.OutputType(), want)
	}
	est, err := env.EstimateCost(ast, sizeEstimator{})
	if err != nil {
		return nil, 0, fmt.Errorf("expr %q cannot be costed: %v", src, err)
	}
	if est.Max > MaxExprCost {
		return nil, 0, fmt.Errorf("expr %q may cost up to %d units; the budget is %d", src, est.Max, MaxExprCost)
	}
	prg, err := env.Program(ast,
		cel.CostLimit(MaxExprCost),
		cel.InterruptCheckFrequency(64),
	)
	if err != nil {
		return nil, 0, fmt.Errorf("expr %q: %v", src, err)
	}
	return prg, est.Max, nil
}

// oneLine folds cel-go's multi-line error (it draws a caret under the source) into one line.
func oneLine(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.Trim(l, "|.^ ") == "" || strings.HasPrefix(l, "|") {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "; ")
}

// compileFor compiles e against fact. Problems are returned as complete sentences prefixed by where.
func (e *Expr) compileFor(fact Fact, want exprKind, where string) []string {
	if e == nil {
		return nil
	}
	env, fields, err := factEnv(fact)
	if err != nil {
		return []string{fmt.Sprintf("%s: cannot build the expression environment for fact %q: %v", where, fact.Name, err)}
	}
	prg, cost, err := compileExpr(env, e.Source, want)
	if err != nil {
		hint := ""
		if strings.Contains(err.Error(), "undeclared reference") {
			hint = fmt.Sprintf(" (fact %q offers %s, player.id and now)", fact.Name, describeFields(fields))
		}
		return []string{fmt.Sprintf("%s %v%s", where, err, hint)}
	}
	e.prog = &exprProgram{prg: prg, fields: fields, cost: cost}
	return nil
}

func describeFields(fields map[string]FieldType) string {
	if len(fields) == 0 {
		return "no fields"
	}
	names := make([]string, 0, len(fields))
	for n, t := range fields {
		names = append(names, "fact."+n+" ("+string(t)+")")
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// ErrExprEval is an expression that compiled but failed when it ran: a division by zero, an
// overflow, the cost limit, the timeout.
var ErrExprEval = errors.New("expression failed")

// eval runs the compiled program over one report.
func (e *Expr) eval(values Values) (ref.Val, error) {
	if e == nil || e.prog == nil {
		return nil, fmt.Errorf("%w: expr %q was never compiled", ErrExprEval, e.sourceOrEmpty())
	}
	act := make(map[string]any, len(e.prog.fields)+2)
	for name, ft := range e.prog.fields {
		v, ok := values[name]
		if !ok {
			continue // an absent variable is an evaluation error if the expression reads it
		}
		switch ft {
		case FieldBoolean:
			act["fact."+name] = v.Bool
		case FieldText:
			act["fact."+name] = v.Text
		case FieldInteger:
			act["fact."+name] = v.Int
		case FieldNumber:
			act["fact."+name] = v.Num
		case FieldTimestamp:
			act["fact."+name] = v.Time
		}
	}
	act["player.id"] = values[valuesPlayerKey].Text
	if now, ok := values[valuesNowKey]; ok {
		act["now"] = now.Time
	} else {
		act["now"] = time.Now()
	}
	ctx, cancel := context.WithTimeout(context.Background(), ExprTimeout)
	defer cancel()
	out, _, err := e.prog.prg.ContextEval(ctx, act)
	if err != nil {
		return nil, fmt.Errorf("%w: %q: %v", ErrExprEval, e.Source, err)
	}
	return out, nil
}

func (e *Expr) sourceOrEmpty() string {
	if e == nil {
		return ""
	}
	return e.Source
}

// Bool evaluates a condition. A failed evaluation answers false: a condition that cannot be
// decided does not count a report, which is the same answer the grammar gives an absent field.
func (e *Expr) Bool(values Values) bool {
	out, err := e.eval(values)
	if err != nil {
		return false
	}
	b, ok := out.Value().(bool)
	return ok && b
}

// Int evaluates a formula. Unlike a condition, a failure is an error: a formula that cannot be
// computed has no honest default, and the report is refused rather than counted as zero.
func (e *Expr) Int(values Values) (int64, error) {
	out, err := e.eval(values)
	if err != nil {
		return 0, err
	}
	n, ok := out.Value().(int64)
	if !ok {
		return 0, fmt.Errorf("%w: %q answered %v, not an int", ErrExprEval, e.Source, out.Type())
	}
	return n, nil
}
