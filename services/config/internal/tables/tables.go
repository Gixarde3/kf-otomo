// Package tables reads the table keywords of a namespace schema (design/17 §2.1) and
// checks documents against them: x-otomo-key makes a column identify a row, and
// x-otomo-ref makes a value the key of a row in another table, often in another
// namespace.
//
// JSON Schema cannot say either thing, and the keywords are invisible to the compiler
// (CFG-F1), so Config checks them here, outside jsonschema (D2):
//
//   - Read checks the keywords themselves when a schema is saved: a key that names no
//     column, a reference with no table, labels on a column that cannot carry them.
//   - KeyIssues checks a document's keys are unique (CFG-F2).
//   - RefIssues checks a document's references land on a row (CFG-F3).
//
// Everything is addressed by JSON Pointer: errors about a schema point into the schema
// document, errors about data point into the data document.
package tables

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"

	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// The keywords, as the admin website writes them (adminui src/config/schemaModel.ts).
const (
	KeyKeyword    = "x-otomo-key"
	RefKeyword    = "x-otomo-ref"
	LabelsKeyword = "x-otomo-labels"
)

// wildcard stands for "every element" in an instance path.
const wildcard = "*"

// maxIssues bounds what one check reports, as schema.Validate does: past a screenful
// the list is noise.
const maxIssues = 100

// Table is an array of objects in the schema: a property whose items are an object
// schema with properties.
type Table struct {
	// Path is where the array sits in a document, one property name per step and "*"
	// for "each element of an array on the way".
	Path []string
	// SchemaPointer is where the array's schema sits in the schema document.
	SchemaPointer string
	// Key is the column x-otomo-key names, "" when the table has none or it is broken.
	Key string
	// KeyType is the key column's type, "string" or "integer".
	KeyType string
	// Columns maps each column to its JSON type, "" when it is not one named type.
	Columns map[string]string
}

// Pointer renders the table's path the way x-otomo-ref's "table" addresses it.
func (t Table) Pointer() string { return pathString(t.Path) }

// Ref is one x-otomo-ref: a scalar whose value is the key of a row of a table.
type Ref struct {
	// Path is where the value sits in a document, "*" for each element of an array.
	Path          []string
	SchemaPointer string
	// Type is the referencing value's JSON type.
	Type      string
	Namespace string
	// Table is a JSON Pointer from the target document's root, such as "/rows".
	Table string
}

// Pointer renders the value's path, "/rows/*/abilityId".
func (r Ref) Pointer() string { return pathString(r.Path) }

// Model is what a schema says about tables.
type Model struct {
	Tables []Table
	Refs   []Ref
}

// TableAt returns the table a reference's pointer names. A pointer can only address a
// table that is not inside another array, because it has no way to say which element.
func (m Model) TableAt(pointer string) (Table, bool) {
	path, ok := parsePointer(pointer)
	if !ok {
		return Table{}, false
	}
	for _, t := range m.Tables {
		if equalPath(t.Path, path) && !containsWildcard(t.Path) {
			return t, true
		}
	}
	return Table{}, false
}

// TargetProblem says why ref cannot point into target, the referenced namespace's
// schema, or "" when it can: the table must exist, have a key, and the key must be of
// the reference's type, or no value could ever match.
func TargetProblem(ref Ref, target Model) string {
	t, ok := target.TableAt(ref.Table)
	switch {
	case !ok:
		return fmt.Sprintf("%s has no table at %s", ref.Namespace, ref.Table)
	case t.Key == "":
		return fmt.Sprintf("the table %s in %s has no %s, so nothing identifies its rows", ref.Table, ref.Namespace, KeyKeyword)
	case t.KeyType != ref.Type:
		return fmt.Sprintf("%s %s is keyed by %s (%s), but this value is %s, so it could never match",
			ref.Namespace, ref.Table, t.Key, typeLabel(t.KeyType), typeLabel(ref.Type))
	}
	return ""
}

func typeLabel(t string) string {
	switch t {
	case "integer":
		return "a whole number"
	case "string":
		return "text"
	}
	return t
}

// HasAnnotations reports whether the schema uses keys or references at all, so a
// caller can skip work for the namespaces that do not.
func (m Model) HasAnnotations() bool {
	if len(m.Refs) > 0 {
		return true
	}
	for _, t := range m.Tables {
		if t.Key != "" {
			return true
		}
	}
	return false
}

// Report is what Read found wrong with the keywords. Errors make the schema unusable
// for keys or references and refuse a save; warnings are worth telling the author but
// change nothing.
type Report struct {
	Errors   []schema.Issue
	Warnings []schema.Issue
}

func (r *Report) errorf(at, format string, args ...any) {
	r.Errors = append(r.Errors, schema.Issue{Pointer: at, Message: fmt.Sprintf(format, args...)})
}

func (r *Report) warnf(at, format string, args ...any) {
	r.Warnings = append(r.Warnings, schema.Issue{Pointer: at, Message: fmt.Sprintf(format, args...)})
}

// Decode reads a JSON document keeping numbers exact, so an integer key above 2^53
// keeps its identity.
func Decode(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// Read parses a schema's table keywords. A schema that does not decode gives an empty
// model; compiling it is someone else's job and reports that.
func Read(schemaBody []byte) (Model, Report) {
	var m Model
	var rep Report
	root, err := Decode(schemaBody)
	if err != nil {
		return m, rep
	}
	visited := map[string]bool{}
	walk(root, "", nil, &m, &rep, visited)
	strays(root, "", visited, &rep)
	return m, rep
}

// walk follows the shapes Config can address in a document: object properties, and the
// items of an array. Anything else (oneOf, $ref, $defs, if/then) is not followed, so a
// keyword there is a stray.
func walk(node any, at string, path []string, m *Model, rep *Report, visited map[string]bool) {
	obj, ok := node.(map[string]any)
	if !ok {
		return
	}
	typ := typeName(obj)

	if _, has := obj[KeyKeyword]; has {
		visited[at+"/"+KeyKeyword] = true
		if t, isTable := readTable(obj, at, path, rep); isTable {
			m.Tables = append(m.Tables, t)
		} else {
			rep.errorf(at+"/"+KeyKeyword, "%s only applies to an array of objects (a table)", KeyKeyword)
		}
	} else if t, isTable := readTable(obj, at, path, nil); isTable {
		m.Tables = append(m.Tables, t)
	}

	if raw, has := obj[RefKeyword]; has {
		visited[at+"/"+RefKeyword] = true
		if ref, ok := readRef(raw, typ, at, path, rep); ok {
			m.Refs = append(m.Refs, ref)
		}
	}
	if raw, has := obj[LabelsKeyword]; has {
		visited[at+"/"+LabelsKeyword] = true
		checkLabels(raw, typ, at, rep)
	}

	if props, ok := obj["properties"].(map[string]any); ok && (typ == "" || typ == "object") {
		for _, name := range sortedKeys(props) {
			walk(props[name], at+"/properties/"+escape(name), appendPath(path, name), m, rep, visited)
		}
	}
	if items, ok := obj["items"].(map[string]any); ok && (typ == "" || typ == "array") {
		walk(items, at+"/items", appendPath(path, wildcard), m, rep, visited)
	}
}

// readTable reads obj as a table when it is one. rep is nil when the caller only wants
// to know: an array without x-otomo-key is still a table, a reference can point at it,
// and it is then the reference that is wrong.
func readTable(obj map[string]any, at string, path []string, rep *Report) (Table, bool) {
	if typeName(obj) != "array" {
		return Table{}, false
	}
	items, ok := obj["items"].(map[string]any)
	if !ok {
		return Table{}, false
	}
	props, ok := items["properties"].(map[string]any)
	if !ok {
		return Table{}, false
	}
	if it := typeName(items); it != "" && it != "object" {
		return Table{}, false
	}

	t := Table{Path: clonePath(path), SchemaPointer: at, Columns: map[string]string{}}
	for name, col := range props {
		if c, ok := col.(map[string]any); ok {
			t.Columns[name] = typeName(c)
		} else {
			t.Columns[name] = ""
		}
	}

	raw, has := obj[KeyKeyword]
	if !has || rep == nil {
		return t, true
	}
	keyAt := at + "/" + KeyKeyword
	key, ok := raw.(string)
	if !ok || key == "" {
		rep.errorf(keyAt, "%s must be the name of a column", KeyKeyword)
		return t, true
	}
	colType, exists := t.Columns[key]
	switch {
	case !exists:
		rep.errorf(keyAt, "the key names column %q, which the table does not have", key)
		return t, true
	case colType != "string" && colType != "integer":
		rep.errorf(keyAt, "the key column %q must be text or a whole number (type string or integer)", key)
		return t, true
	}
	t.Key, t.KeyType = key, colType
	if !requires(items, key) {
		rep.warnf(at+"/items/required",
			"key column %q is not required, so a row without it cannot be referenced or told apart", key)
	}
	return t, true
}

func readRef(raw any, typ, at string, path []string, rep *Report) (Ref, bool) {
	refAt := at + "/" + RefKeyword
	obj, ok := raw.(map[string]any)
	if !ok {
		rep.errorf(refAt, `%s must be {"namespace": "...", "table": "/rows"}`, RefKeyword)
		return Ref{}, false
	}
	ns, _ := obj["namespace"].(string)
	table, _ := obj["table"].(string)
	bad := false
	if strings.TrimSpace(ns) == "" {
		rep.errorf(refAt+"/namespace", "name the namespace the reference points into")
		bad = true
	}
	if _, valid := parsePointer(table); !valid {
		rep.errorf(refAt+"/table", "the table must be a JSON Pointer from the document root, such as /rows")
		bad = true
	}
	if typ != "string" && typ != "integer" {
		rep.errorf(refAt, "a reference must be text or a whole number (type string or integer), like the key it matches")
		bad = true
	}
	if bad {
		return Ref{}, false
	}
	return Ref{
		Path: clonePath(path), SchemaPointer: at, Type: typ,
		Namespace: ns, Table: table,
	}, true
}

var wholeNumber = regexp.MustCompile(`^-?\d+$`)

func checkLabels(raw any, typ, at string, rep *Report) {
	labelsAt := at + "/" + LabelsKeyword
	obj, ok := raw.(map[string]any)
	if !ok {
		rep.errorf(labelsAt, `%s must map each value to its label, such as {"7": "Burn"}`, LabelsKeyword)
		return
	}
	if typ != "string" && typ != "integer" {
		rep.errorf(labelsAt, "labels apply to text or whole-number values (type string or integer)")
		return
	}
	for _, value := range sortedKeys(obj) {
		if _, ok := obj[value].(string); !ok {
			rep.errorf(labelsAt+"/"+escape(value), "the label for %q must be text", value)
		}
		if typ == "integer" && !wholeNumber.MatchString(value) {
			rep.errorf(labelsAt+"/"+escape(value), "%q is not a whole number, so no value of this column can have it", value)
		}
	}
}

// strays reports a keyword in a place walk does not follow. The keyword does nothing
// there, which is almost never what its author meant.
func strays(node any, at string, visited map[string]bool, rep *Report) {
	switch v := node.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			child := at + "/" + escape(k)
			switch k {
			case KeyKeyword, RefKeyword, LabelsKeyword:
				if !visited[child] {
					rep.warnf(child, "%s has no effect here: Config only reads it on a property or array item it can reach without oneOf, anyOf, allOf or $ref", k)
				}
				continue
			case "enum", "const", "default", "examples":
				// Values, not schemas.
				continue
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
				// The keys here are names, not keywords.
				if names, ok := v[k].(map[string]any); ok {
					for _, name := range sortedKeys(names) {
						strays(names[name], child+"/"+escape(name), visited, rep)
					}
				}
				continue
			}
			strays(v[k], child, visited, rep)
		}
	case []any:
		for i, e := range v {
			strays(e, fmt.Sprintf("%s/%d", at, i), visited, rep)
		}
	}
}

// ---------------------------------------------------------------------------
// Checking data
// ---------------------------------------------------------------------------

// Located is one value found in a document, with where it was.
type Located struct {
	Pointer string
	Value   any
}

// Expand finds every value at path in doc, following "*" into each array element. A
// step that is missing or of the wrong shape yields nothing: the schema reports shapes.
func Expand(doc any, path []string) []Located {
	out := []Located{}
	var step func(node any, at string, rest []string)
	step = func(node any, at string, rest []string) {
		if len(rest) == 0 {
			out = append(out, Located{Pointer: at, Value: node})
			return
		}
		if rest[0] == wildcard {
			arr, ok := node.([]any)
			if !ok {
				return
			}
			for i, e := range arr {
				step(e, fmt.Sprintf("%s/%d", at, i), rest[1:])
			}
			return
		}
		obj, ok := node.(map[string]any)
		if !ok {
			return
		}
		child, ok := obj[rest[0]]
		if !ok {
			return
		}
		step(child, at+"/"+escape(rest[0]), rest[1:])
	}
	step(doc, "", path)
	return out
}

// KeyOf is a value's identity as a key: strings and integers never equal each other,
// and 7, 7.0 and 7e0 are the same integer. ok is false for anything that cannot be a key.
func KeyOf(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return "s:" + x, true
	case json.Number:
		r, ok := new(big.Rat).SetString(x.String())
		if !ok || !r.IsInt() {
			return "", false
		}
		return "n:" + r.Num().String(), true
	case float64:
		r := new(big.Rat)
		if r.SetFloat64(x) == nil || !r.IsInt() {
			return "", false
		}
		return "n:" + r.Num().String(), true
	}
	return "", false
}

// DisplayKey renders a value for a message: strings quoted, numbers as written.
func DisplayKey(v any) string {
	if s, ok := v.(string); ok {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprint(v)
}

// KeyIssues reports every row whose key repeats an earlier row's in the same array. The
// issue sits on the repeated cell, so the editor can mark it.
func KeyIssues(m Model, doc any) []schema.Issue {
	var issues []schema.Issue
	for _, t := range m.Tables {
		if t.Key == "" {
			continue
		}
		for _, arr := range Expand(doc, t.Path) {
			rows, ok := arr.Value.([]any)
			if !ok {
				continue
			}
			first := map[string]int{}
			for i, row := range rows {
				obj, ok := row.(map[string]any)
				if !ok {
					continue
				}
				v, ok := obj[t.Key]
				if !ok {
					continue
				}
				k, ok := KeyOf(v)
				if !ok {
					continue
				}
				if j, dup := first[k]; dup {
					issues = append(issues, schema.Issue{
						Pointer: fmt.Sprintf("%s/%d/%s", arr.Pointer, i, escape(t.Key)),
						Message: fmt.Sprintf("%s %s is already used by %s/%d", t.Key, DisplayKey(v), arr.Pointer, j),
					})
					if len(issues) == maxIssues {
						return issues
					}
					continue
				}
				first[k] = i
			}
		}
	}
	return issues
}

// Keys collects the keys of a table's rows in doc. It is what a reference into that
// table is checked against.
func Keys(t Table, doc any) map[string]bool {
	keys := map[string]bool{}
	if t.Key == "" {
		return keys
	}
	for _, arr := range Expand(doc, t.Path) {
		rows, _ := arr.Value.([]any)
		for _, row := range rows {
			obj, ok := row.(map[string]any)
			if !ok {
				continue
			}
			if k, ok := KeyOf(obj[t.Key]); ok {
				keys[k] = true
			}
		}
	}
	return keys
}

// Target is what a reference resolves to: the keys of the rows it may point at, or the
// reason it cannot be checked at all ("balance.abilities is not in this release").
type Target struct {
	Keys    map[string]bool
	Problem string
}

// Resolver finds the rows one reference points into. Callers cache by (namespace,
// table): a schema with ten references into one table resolves it once.
type Resolver func(ref Ref) Target

// RefIssues reports every reference value in doc that matches no row of its table. A
// reference that cannot be resolved at all is one issue at its column, not one per row.
// A null value is not a reference and is skipped; whether it is allowed is the schema's.
func RefIssues(m Model, doc any, resolve Resolver) []schema.Issue {
	var issues []schema.Issue
	for _, ref := range m.Refs {
		values := Expand(doc, ref.Path)
		if len(values) == 0 {
			continue
		}
		target := resolve(ref)
		if target.Problem != "" {
			issues = append(issues, schema.Issue{Pointer: ref.Pointer(), Message: target.Problem})
			if len(issues) == maxIssues {
				return issues
			}
			continue
		}
		for _, v := range values {
			if v.Value == nil {
				continue
			}
			k, ok := KeyOf(v.Value)
			if !ok || target.Keys[k] {
				continue
			}
			issues = append(issues, schema.Issue{
				Pointer: v.Pointer,
				Message: fmt.Sprintf("no row of %s %s has the key %s", ref.Namespace, ref.Table, DisplayKey(v.Value)),
			})
			if len(issues) == maxIssues {
				return issues
			}
		}
	}
	return issues
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// typeName is a schema's "type" when it names one type. ["integer", "null"] counts as
// integer: a nullable column is still a column of that type.
func typeName(obj map[string]any) string {
	switch t := obj["type"].(type) {
	case string:
		return t
	case []any:
		name := ""
		for _, e := range t {
			s, _ := e.(string)
			if s == "null" {
				continue
			}
			if name != "" || s == "" {
				return ""
			}
			name = s
		}
		return name
	}
	return ""
}

func requires(obj map[string]any, name string) bool {
	list, _ := obj["required"].([]any)
	for _, e := range list {
		if e == name {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")
var pointerUnescaper = strings.NewReplacer("~1", "/", "~0", "~")

func escape(token string) string { return pointerEscaper.Replace(token) }

// parsePointer reads an RFC 6901 pointer into property names. The root ("") is not a
// table, and "*" is a name here like any other: the pointer cannot mean "every".
func parsePointer(p string) ([]string, bool) {
	if p == "" || p[0] != '/' {
		return nil, false
	}
	parts := strings.Split(p[1:], "/")
	for i, part := range parts {
		parts[i] = pointerUnescaper.Replace(part)
	}
	return parts, true
}

func pathString(path []string) string {
	var sb strings.Builder
	for _, p := range path {
		sb.WriteByte('/')
		if p == wildcard {
			sb.WriteString(p)
			continue
		}
		sb.WriteString(escape(p))
	}
	return sb.String()
}

func equalPath(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func containsWildcard(p []string) bool {
	for _, s := range p {
		if s == wildcard {
			return true
		}
	}
	return false
}

func clonePath(p []string) []string { return append([]string(nil), p...) }

func appendPath(p []string, name string) []string {
	out := make([]string, len(p)+1)
	copy(out, p)
	out[len(p)] = name
	return out
}
