package nsrules

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/cel-go/cel"

	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// Expressions in the economy's rules documents (design/44 §2): what Config can check when a draft
// is saved, so a typo is reported in the editor and not only when the economy service refuses the
// release.
//
// The economy service is the authority: it compiles every expression against the fact it belongs
// to, costs it and refuses the whole release on any problem (services/economy/internal/rules,
// expr.go). Config checks what one document can show on its own:
//
//   - economy.tasks declares the facts its tracks listen to, so a track's `when`, its streak's
//     `continue` and `reset` and a `measure` expression are compiled against the fact's typed
//     fields here exactly as the economy will: a field the fact does not declare, a type mismatch
//     or an expression answering the wrong type is a draft error.
//   - economy.rules' entitlement triggers name facts declared in the other document, so their
//     expressions are only parsed: a syntax error is reported, a misspelt field is the economy's
//     to report at load (and `otomo economy replay` shows it before publishing).
//
// The environment must match the economy's: fact.<field> in its declared type, player.id, now.

// economyExprMaxLength mirrors the economy's MaxExprLength.
const economyExprMaxLength = 1024

// EconomyTasks checks the expressions of an economy.tasks draft.
func EconomyTasks(doc []byte) []schema.Issue {
	var root struct {
		Facts map[string]struct {
			Fields map[string]string `json:"fields"`
		} `json:"facts"`
		Tracks []json.RawMessage `json:"tracks"`
	}
	if json.Unmarshal(doc, &root) != nil {
		return nil
	}
	var issues []schema.Issue
	for i, raw := range root.Tracks {
		var tr struct {
			On      string          `json:"on"`
			When    json.RawMessage `json:"when"`
			Measure json.RawMessage `json:"measure"`
		}
		if json.Unmarshal(raw, &tr) != nil {
			continue
		}
		base := fmt.Sprintf("/tracks/%d", i)
		fact, declared := root.Facts[tr.On]
		var env *cel.Env
		if declared {
			env = factEnv(fact.Fields)
		}
		issues = append(issues, conditionExprs(env, tr.When, base+"/when")...)
		if len(tr.Measure) == 0 {
			continue
		}
		var m struct {
			Expr   *string `json:"expr"`
			Streak *struct {
				Continue json.RawMessage `json:"continue"`
				Reset    json.RawMessage `json:"reset"`
			} `json:"streak"`
		}
		if json.Unmarshal(tr.Measure, &m) != nil {
			continue
		}
		if m.Expr != nil {
			if msg := checkExpr(env, *m.Expr, cel.IntType); msg != "" {
				issues = append(issues, schema.Issue{Pointer: base + "/measure/expr", Message: msg})
			}
		}
		if m.Streak != nil {
			issues = append(issues, conditionExprs(env, m.Streak.Continue, base+"/measure/streak/continue")...)
			issues = append(issues, conditionExprs(env, m.Streak.Reset, base+"/measure/streak/reset")...)
		}
	}
	return issues
}

// EconomyRules parses the expressions of an economy.rules draft's entitlement triggers.
func EconomyRules(doc []byte) []schema.Issue {
	var root struct {
		Triggers []struct {
			When json.RawMessage `json:"when"`
			Pick []struct {
				When json.RawMessage `json:"when"`
			} `json:"pick"`
		} `json:"entitlement_triggers"`
	}
	if json.Unmarshal(doc, &root) != nil {
		return nil
	}
	var issues []schema.Issue
	for i, t := range root.Triggers {
		base := fmt.Sprintf("/entitlement_triggers/%d", i)
		issues = append(issues, conditionExprs(nil, t.When, base+"/when")...)
		for j, p := range t.Pick {
			issues = append(issues, conditionExprs(nil, p.When, fmt.Sprintf("%s/pick/%d/when", base, j))...)
		}
	}
	return issues
}

// conditionExprs walks one condition tree (all/any/not nest; expr is a leaf) and checks each
// expression. A nil env parses only.
func conditionExprs(env *cel.Env, raw json.RawMessage, ptr string) []schema.Issue {
	if len(raw) == 0 {
		return nil
	}
	var node map[string]json.RawMessage
	if json.Unmarshal(raw, &node) != nil {
		return nil
	}
	var issues []schema.Issue
	if e, ok := node["expr"]; ok {
		var src string
		if json.Unmarshal(e, &src) != nil {
			return []schema.Issue{{Pointer: ptr + "/expr", Message: "expr must be a string"}}
		}
		if msg := checkExpr(env, src, cel.BoolType); msg != "" {
			issues = append(issues, schema.Issue{Pointer: ptr + "/expr", Message: msg})
		}
	}
	for _, comb := range []string{"all", "any"} {
		var list []json.RawMessage
		if json.Unmarshal(node[comb], &list) == nil {
			for i, c := range list {
				issues = append(issues, conditionExprs(env, c, fmt.Sprintf("%s/%s/%d", ptr, comb, i))...)
			}
		}
	}
	if n, ok := node["not"]; ok {
		issues = append(issues, conditionExprs(env, n, ptr+"/not")...)
	}
	return issues
}

// checkExpr returns why src is not a usable expression answering want, or "". With a nil env it
// only parses.
func checkExpr(env *cel.Env, src string, want *cel.Type) string {
	if strings.TrimSpace(src) == "" {
		return "expr is empty"
	}
	if len(src) > economyExprMaxLength {
		return fmt.Sprintf("expr is %d bytes; at most %d", len(src), economyExprMaxLength)
	}
	if env == nil {
		parser, err := cel.NewEnv()
		if err != nil {
			return ""
		}
		if _, iss := parser.Parse(src); iss != nil && iss.Err() != nil {
			return "expr does not parse: " + foldError(iss.Err().Error())
		}
		return ""
	}
	ast, iss := env.Compile(src)
	if iss != nil && iss.Err() != nil {
		return "expr does not compile: " + foldError(iss.Err().Error())
	}
	if !ast.OutputType().IsExactType(want) {
		return fmt.Sprintf("expr answers %s; it must answer %s", ast.OutputType(), want)
	}
	return ""
}

// factEnv is the economy's expression environment for one declared fact.
func factEnv(fields map[string]string) *cel.Env {
	opts := []cel.EnvOption{
		cel.Variable("player.id", cel.StringType),
		cel.Variable("now", cel.TimestampType),
	}
	names := make([]string, 0, len(fields))
	for n := range fields {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !celQualified(n) {
			continue
		}
		var t *cel.Type
		switch fields[n] {
		case "boolean":
			t = cel.BoolType
		case "text":
			t = cel.StringType
		case "integer":
			t = cel.IntType
		case "number":
			t = cel.DoubleType
		case "timestamp":
			t = cel.TimestampType
		default:
			continue
		}
		opts = append(opts, cel.Variable("fact."+n, t))
	}
	env, err := cel.NewEnv(opts...)
	if err != nil {
		return nil
	}
	return env
}

var celReserved = map[string]bool{
	"true": true, "false": true, "null": true, "in": true, "as": true, "break": true, "const": true,
	"continue": true, "else": true, "for": true, "function": true, "if": true, "import": true,
	"let": true, "loop": true, "package": true, "namespace": true, "return": true, "var": true,
	"void": true, "while": true,
}

// celQualified reports whether a field name can be written as a CEL qualified name.
func celQualified(name string) bool {
	for _, seg := range strings.Split(name, ".") {
		if seg == "" || celReserved[seg] {
			return false
		}
		for i, c := range seg {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || (i > 0 && c >= '0' && c <= '9')) {
				return false
			}
		}
	}
	return true
}

func foldError(s string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "|") || strings.Trim(l, "|.^ ") == "" {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "; ")
}
