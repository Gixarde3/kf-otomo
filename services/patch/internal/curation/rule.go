// Package curation computes recording lists from operator-written rules.
//
// A manual list (package curated) is an order somebody published. A rule is the other
// way to get a list: the operator states WHAT belongs in it (a lookback window, filters
// on tags and on the recording's opaque metadata, a numeric value to rank by, a size)
// and how often to recompute it, and Patch evaluates that against the recordings it
// holds and serves the result at the same GET /patch/v1/recordings?list=<name> route.
//
// The feature is generic and opt-in on purpose. Nothing here names a game's concept: a
// tag is an opaque string, a metadata path is a dotted key into an opaque JSON object, an
// order is "this path, as a number". Which tags, which keys, which window mean anything
// is the operator's, assigned in the admin UI and published in the `patch.curation`
// namespace. A deployment that never publishes a rule runs none of this: the namespace is
// seeded disabled and empty, the worker has nothing to evaluate and a list request
// behaves exactly as it did.
//
// The document, with every rule in the shape Parse accepts:
//
//	{"lists": [
//	  {
//	    "name":    "highlights",
//	    "enabled": true,
//	    "window":  "6h",
//	    "refresh": "3h",
//	    "limit":   20,
//	    "filters": [
//	      {"tag":  {"equals": "featured"}},
//	      {"tag":  {"prefix": "mode:"}},
//	      {"meta": {"path": "players", "op": "gte", "value": 4}}
//	    ],
//	    "order": {"meta": "score", "direction": "desc"}
//	  }
//	]}
package curation

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

// Namespace is the Config namespace the rules are published in. Like patch.curated it is a
// fixed name and is read from the live release.
const Namespace = "patch.curation"

// Bounds. Each is a budget for the same reason every other limit in this service is: the
// document is read into memory on every reload and each rule costs a query per refresh, so
// the size of both is a quantity an operator could otherwise choose for the service.
const (
	MaxRules         = 32
	MaxFilters       = 16
	MaxLimit         = 500
	MaxInValues      = 64
	MaxStringValue   = 256
	MaxPathSegments  = 8
	MaxPathLength    = 128
	MaxDocumentBytes = 256 << 10

	MinRefresh = time.Minute
	MaxRefresh = 7 * 24 * time.Hour
	MinWindow  = time.Minute
	MaxWindow  = 366 * 24 * time.Hour
)

// Operators of a meta filter.
const (
	OpEq     = "eq"
	OpNe     = "ne"
	OpGt     = "gt"
	OpGte    = "gte"
	OpLt     = "lt"
	OpLte    = "lte"
	OpIn     = "in"
	OpExists = "exists"
)

// Directions of an order.
const (
	Desc = "desc"
	Asc  = "asc"
)

var (
	namePattern     = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	durationPattern = regexp.MustCompile(`^([1-9][0-9]{0,5})(m|h|d)$`)
	segmentPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// ErrInvalidDocument is the class of a refusal of the whole document: it is not JSON, not
// the {"lists": [...]} shape, or has more rules than the budget. A refused document leaves
// the last good rules in place. A fault in ONE rule is not this: it is reported on that
// rule (see Entry.Errors) and the others keep running.
var ErrInvalidDocument = errors.New("invalid curation document")

// FieldError is one precise refusal: the path to the field, in the document's own
// spelling, and what is wrong with it.
type FieldError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (e FieldError) String() string { return e.Path + ": " + e.Message }

// Rule is one curated list's definition, in the wire spelling.
type Rule struct {
	Name    string   `json:"name"`
	Enabled bool     `json:"enabled"`
	Window  string   `json:"window"`
	Refresh string   `json:"refresh"`
	Limit   int      `json:"limit"`
	Filters []Filter `json:"filters"`
	Order   *Order   `json:"order,omitempty"`
}

// Filter is one condition. Exactly one of Tag and Meta is set.
type Filter struct {
	Tag  *TagFilter  `json:"tag,omitempty"`
	Meta *MetaFilter `json:"meta,omitempty"`
}

// TagFilter holds the recording to a tag: exactly one of Equals (the recording carries that
// tag) and Prefix (it carries some tag that begins with the prefix).
type TagFilter struct {
	Equals *string `json:"equals,omitempty"`
	Prefix *string `json:"prefix,omitempty"`
}

// MetaFilter compares one value inside the recording's opaque meta object. Path is dot
// notation into objects ("a.b" is meta["a"]["b"]); Value's type depends on Op.
type MetaFilter struct {
	Path  string          `json:"path"`
	Op    string          `json:"op"`
	Value json.RawMessage `json:"value"`
}

// Order ranks by a numeric meta value. A recording without a number at Meta sorts last in
// either direction.
type Order struct {
	Meta      string `json:"meta"`
	Direction string `json:"direction"`
}

// Compiled is a validated rule plus what is derived from it.
type Compiled struct {
	Rule
	WindowD  time.Duration `json:"-"`
	RefreshD time.Duration `json:"-"`
	// Hash identifies WHAT the rule selects: name, window, limit, filters and order. It
	// leaves out `enabled` (a toggle does not change a selection) and `refresh` (it
	// changes when a selection is redone, never what it is). A stored snapshot whose hash
	// differs from the rule's was made by another rule and is recomputed at once.
	Hash string `json:"-"`
}

// Entry is one rule of a loaded document: the rule as written and, when it is not usable,
// why. A rule with Errors is never evaluated and never served; the rest of the document is.
type Entry struct {
	Index    int
	Rule     Rule
	Compiled *Compiled
	Errors   []FieldError
}

// Document is a parsed document: every rule, in order, each usable or carrying its errors.
type Document struct {
	Entries []Entry
}

// Parse decodes a document. A fault in the document itself is ErrInvalidDocument; a fault in
// one rule is recorded on that rule's Entry so the operator sees all of them at once and the
// healthy rules keep working.
//
// Unknown fields are refused at every level. A misspelt "refresh" that silently defaulted
// would be a rule that never recomputes, and the cheapest way to make that impossible is to
// accept exactly one spelling.
func Parse(body []byte) (Document, error) {
	if len(body) == 0 {
		return Document{}, fmt.Errorf("%w: empty document", ErrInvalidDocument)
	}
	if len(body) > MaxDocumentBytes {
		return Document{}, fmt.Errorf("%w: %d bytes, at most %d", ErrInvalidDocument, len(body), MaxDocumentBytes)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return Document{}, fmt.Errorf("%w: %v", ErrInvalidDocument, err)
	}
	for k := range top {
		if k != "lists" {
			return Document{}, fmt.Errorf("%w: unknown member %q, the document is {\"lists\": [...]}", ErrInvalidDocument, k)
		}
	}
	rawLists, ok := top["lists"]
	if !ok {
		return Document{}, fmt.Errorf("%w: lists is required", ErrInvalidDocument)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(rawLists, &items); err != nil {
		return Document{}, fmt.Errorf("%w: lists must be an array of rules", ErrInvalidDocument)
	}
	if len(items) > MaxRules {
		return Document{}, fmt.Errorf("%w: %d rules, at most %d", ErrInvalidDocument, len(items), MaxRules)
	}

	doc := Document{Entries: make([]Entry, 0, len(items))}
	seen := make(map[string]int, len(items))
	for i, raw := range items {
		prefix := fmt.Sprintf("lists[%d]", i)
		rule, c, errs := ParseRule(raw, prefix)
		if rule.Name != "" {
			if first, dup := seen[rule.Name]; dup {
				errs = append(errs, FieldError{prefix + ".name",
					fmt.Sprintf("%q is already the name of lists[%d]; a list has one rule", rule.Name, first)})
				c = nil
			} else {
				seen[rule.Name] = i
			}
		}
		doc.Entries = append(doc.Entries, Entry{Index: i, Rule: rule, Compiled: c, Errors: errs})
	}
	return doc, nil
}

// ParseRule strictly decodes and validates one rule. prefix is the path the rule has in its
// document ("lists[2]"), or "" for a rule posted on its own. The Compiled result is nil
// whenever errs is non-empty.
func ParseRule(raw []byte, prefix string) (Rule, *Compiled, []FieldError) {
	at := func(p string) string {
		if prefix == "" {
			return p
		}
		if p == "" {
			return prefix
		}
		return prefix + "." + p
	}

	var rule Rule
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rule); err != nil {
		return rule, nil, []FieldError{{Path: at(""), Message: decodeMessage(err)}}
	}
	if dec.More() {
		return rule, nil, []FieldError{{Path: at(""), Message: "unexpected data after the rule"}}
	}

	c, errs := rule.compile(at)
	if len(errs) > 0 {
		return rule, nil, errs
	}
	return rule, c, nil
}

// decodeMessage turns encoding/json's complaint into one that names the field, without the
// Go type names an operator should not have to read.
func decodeMessage(err error) string {
	var ute *json.UnmarshalTypeError
	if errors.As(err, &ute) {
		field := ute.Field
		if field == "" {
			field = "value"
		}
		return fmt.Sprintf("%s must be %s, not %s", field, jsonKind(ute.Type.String()), ute.Value)
	}
	return strings.TrimPrefix(err.Error(), "json: ")
}

func jsonKind(goType string) string {
	switch {
	case strings.HasPrefix(goType, "[]"):
		return "an array"
	case goType == "string":
		return "a string"
	case goType == "bool":
		return "a boolean"
	case strings.HasPrefix(goType, "int"), strings.HasPrefix(goType, "float"):
		return "a number"
	default:
		return "an object"
	}
}

// compile validates every field and derives the durations and the hash. It reports every
// fault it finds, not the first, so an operator fixes a rule in one pass.
func (r Rule) compile(at func(string) string) (*Compiled, []FieldError) {
	var errs []FieldError
	add := func(path, format string, args ...any) {
		errs = append(errs, FieldError{Path: at(path), Message: fmt.Sprintf(format, args...)})
	}

	switch {
	case r.Name == "":
		add("name", "is required")
	case !namePattern.MatchString(r.Name):
		add("name", "%q must match %s", r.Name, namePattern)
	}

	window, err := parseDuration(r.Window)
	switch {
	case r.Window == "":
		add("window", "is required, e.g. \"6h\"")
	case err != nil:
		add("window", "%v", err)
	case window < MinWindow || window > MaxWindow:
		add("window", "%q is outside %s to %dd", r.Window, "1m", int(MaxWindow/(24*time.Hour)))
	}

	refresh, err := parseDuration(r.Refresh)
	switch {
	case r.Refresh == "":
		add("refresh", "is required, e.g. \"3h\"")
	case err != nil:
		add("refresh", "%v", err)
	case refresh < MinRefresh:
		add("refresh", "%q is below the 1m minimum", r.Refresh)
	case refresh > MaxRefresh:
		add("refresh", "%q is above the %dd maximum", r.Refresh, int(MaxRefresh/(24*time.Hour)))
	}

	if r.Limit < 1 || r.Limit > MaxLimit {
		add("limit", "%d must be between 1 and %d", r.Limit, MaxLimit)
	}

	if len(r.Filters) > MaxFilters {
		add("filters", "%d filters, at most %d", len(r.Filters), MaxFilters)
	}
	for i, f := range r.Filters {
		f.validate(func(p, format string, args ...any) {
			add(fmt.Sprintf("filters[%d]", i)+p, format, args...)
		})
	}

	if r.Order != nil {
		o := r.Order
		if err := validatePath(o.Meta); err != nil {
			add("order.meta", "%v", err)
		}
		if o.Direction != Desc && o.Direction != Asc {
			add("order.direction", "%q must be %q or %q", o.Direction, Desc, Asc)
		}
	}

	if len(errs) > 0 {
		return nil, errs
	}
	c := &Compiled{Rule: r, WindowD: window, RefreshD: refresh}
	c.Hash = r.hash()
	return c, nil
}

func (f Filter) validate(add func(path, format string, args ...any)) {
	switch {
	case f.Tag != nil && f.Meta != nil:
		add("", "must set exactly one of tag and meta, not both")
	case f.Tag == nil && f.Meta == nil:
		add("", "must set exactly one of tag and meta")
	case f.Tag != nil:
		t := f.Tag
		switch {
		case t.Equals != nil && t.Prefix != nil:
			add(".tag", "must set exactly one of equals and prefix, not both")
		case t.Equals == nil && t.Prefix == nil:
			add(".tag", "must set exactly one of equals and prefix")
		case t.Equals != nil:
			if !recording.ValidateTag(*t.Equals) {
				add(".tag.equals", "%q is not a valid tag: 1-64 characters of letters, digits and _.:-, starting with a letter or digit", *t.Equals)
			}
		default:
			if !recording.ValidateTag(*t.Prefix) {
				add(".tag.prefix", "%q is not a valid tag prefix: 1-64 characters of letters, digits and _.:-, starting with a letter or digit", *t.Prefix)
			}
		}
	default:
		f.Meta.validate(add)
	}
}

func (m *MetaFilter) validate(add func(path, format string, args ...any)) {
	if err := validatePath(m.Path); err != nil {
		add(".meta.path", "%v", err)
	}
	kind, text := valueKind(m.Value)
	switch m.Op {
	case OpEq, OpNe:
		if kind != "string" && kind != "number" && kind != "boolean" {
			add(".meta.value", "%s takes a string, a number or a boolean, not %s", m.Op, kind)
		} else if kind == "string" && utf8.RuneCountInString(text) > MaxStringValue {
			add(".meta.value", "a string value is at most %d characters", MaxStringValue)
		}
	case OpGt, OpGte, OpLt, OpLte:
		if kind != "number" {
			add(".meta.value", "%s compares numbers only, and the value is %s", m.Op, kind)
		}
	case OpIn:
		validateIn(m.Value, kind, add)
	case OpExists:
		if kind != "boolean" {
			add(".meta.value", "exists takes true or false, not %s", kind)
		}
	case "":
		add(".meta.op", "is required: eq, ne, gt, gte, lt, lte, in or exists")
	default:
		add(".meta.op", "%q must be one of eq, ne, gt, gte, lt, lte, in, exists", m.Op)
	}
}

func validateIn(raw json.RawMessage, kind string, add func(path, format string, args ...any)) {
	if kind != "array" {
		add(".meta.value", "in takes an array of values, not %s", kind)
		return
	}
	var items []json.RawMessage
	_ = json.Unmarshal(raw, &items)
	if len(items) == 0 || len(items) > MaxInValues {
		add(".meta.value", "in takes 1 to %d values, got %d", MaxInValues, len(items))
		return
	}
	for i, it := range items {
		k, text := valueKind(it)
		if k != "string" && k != "number" && k != "boolean" {
			add(fmt.Sprintf(".meta.value[%d]", i), "must be a string, a number or a boolean, not %s", k)
		} else if k == "string" && utf8.RuneCountInString(text) > MaxStringValue {
			add(fmt.Sprintf(".meta.value[%d]", i), "a string value is at most %d characters", MaxStringValue)
		}
	}
}

// valueKind classifies a JSON value: "missing", "null", "string", "number", "boolean",
// "array" or "object". For a string it also returns the decoded text.
func valueKind(raw json.RawMessage) (kind, text string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "missing", ""
	}
	switch raw[0] {
	case 'n':
		return "null", ""
	case 't', 'f':
		return "boolean", ""
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "string", ""
		}
		return "string", s
	case '[':
		return "array", ""
	case '{':
		return "object", ""
	default:
		return "number", ""
	}
}

// validatePath checks a dot-notation path into meta: 1 to 8 segments of letters, digits,
// '_' and '-'. The alphabet is narrow because a segment becomes a key of a jsonb path
// lookup, and one spelling of each path is enough.
func validatePath(p string) error {
	if p == "" {
		return errors.New("is required, a dotted path into meta such as \"a.b\"")
	}
	if len(p) > MaxPathLength {
		return fmt.Errorf("is %d characters, at most %d", len(p), MaxPathLength)
	}
	segs := strings.Split(p, ".")
	if len(segs) > MaxPathSegments {
		return fmt.Errorf("%q has %d segments, at most %d", p, len(segs), MaxPathSegments)
	}
	for _, s := range segs {
		if !segmentPattern.MatchString(s) {
			return fmt.Errorf("%q: each dot-separated segment is letters, digits, '_' or '-'", p)
		}
	}
	return nil
}

// pathElems splits a validated dot path into the elements a jsonb #> lookup takes.
func pathElems(p string) []string { return strings.Split(p, ".") }

// parseDuration reads "<n>m", "<n>h" or "<n>d". One unit, no sums: the document's other
// readers (the admin page, a schema) have to agree on the spelling, and a single
// integer-and-unit form is the one all three can check.
func parseDuration(s string) (time.Duration, error) {
	m := durationPattern.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("%q must be a whole number and one unit: m, h or d (for example \"90m\", \"6h\", \"7d\")", s)
	}
	n, _ := strconv.Atoi(m[1])
	unit := map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
	return time.Duration(n) * unit, nil
}

// hash digests the selection-defining fields of the rule in a fixed order.
func (r Rule) hash() string {
	sel := struct {
		Name    string   `json:"name"`
		Window  string   `json:"window"`
		Limit   int      `json:"limit"`
		Filters []Filter `json:"filters"`
		Order   *Order   `json:"order"`
	}{r.Name, r.Window, r.Limit, r.Filters, r.Order}
	if sel.Filters == nil {
		sel.Filters = []Filter{}
	}
	b, _ := json.Marshal(sel)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
