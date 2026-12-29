// Package ext holds the instance-declared extension fields for one entity of this
// service: the fields a game puts on an otomo entity without otomo learning that game's
// vocabulary (design/28-extensions.md).
//
// The document is a Config namespace, read the way `session.rules` and `session.rank` are
// read — Patch serves the live release's documents on its internal listener, and Session
// never talks to Config itself. Its shape is:
//
//	{
//	  "schema": {
//	    "type": "object",
//	    "additionalProperties": false,
//	    "properties": {
//	      "elo":    { "type": "number" },
//	      "streak": { "type": "integer" },
//	      "flags":  { "type": "array", "items": { "type": "string" } }
//	    }
//	  },
//	  "indexes": [ { "path": "elo", "type": "number" } ]
//	}
//
// schema is an ordinary JSON Schema (draft 2020-12) for the *value* of the `ext` column,
// compiled at load and never sent anywhere. otomo does not close it itself: whether an
// unknown key is an error is the published schema's answer. The reference schemas ship
// with "additionalProperties": false, which is what makes a misspelt key a 400 at the
// writer instead of a stored typo; an instance that publishes true gets what it asked for,
// and unknown keys are accepted and unvalidated.
//
// indexes is the queryability half: a declared field becomes a Postgres expression index
// so that "the players near my rating" is not a table scan. Whether one is actually built
// is an instance's decision, taken with SESSION_EXT_INDEXES (see index.go); the code path
// exists either way, so turning it on later is a configuration change and not a release.
//
// Default is the document an instance publishes when it publishes nothing: a schema that
// declares no fields and closes itself. That is not a permissive default — with no
// extensions declared, every non-empty write is refused rather than stored unvalidated.
package ext

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Namespace is the Config namespace that holds the player extension document: one
// namespace per entity, so a game versions its player fields and its party fields
// independently.
const Namespace = "ext.session.player"

// MaxBytes is the largest `ext` Session stores for one player. Otomo owns this limit, not
// the game: a schema cannot be trusted to bound a value that ends up in every profile row
// and in the player's own response. Four kilobytes is a few dozen fields — the size of
// declarative state — and two orders of magnitude short of a document, which is what
// Config and the loadout are for. The column enforces the same number (migration 00009),
// so a writer that bypasses this package cannot store more either.
const MaxBytes = 4 << 10

// maxDocumentBytes caps the Config document the loader reads from Patch. A schema plus a
// short index list is a few kilobytes; anything near this is not one.
const maxDocumentBytes = 1 << 20

// maxIndexes bounds the declared index list. An index is a cost the instance has chosen
// to pay, and a list this long is a mistake rather than a design.
const maxIndexes = 16

// The kinds of field an index may be declared over, and the Postgres type each becomes.
// They are the JSON types a scalar field can have. object and array are refused: a
// Postgres expression index over a jsonb subtree would answer a different question than
// the one a caller asks, and "find the player whose flags contain x" belongs to a column
// of its own, not to a game's extension.
const (
	TypeNumber  = "number"  // numeric
	TypeInteger = "integer" // bigint
	TypeString  = "string"  // text
	TypeBoolean = "boolean" // boolean
)

// pathPattern is what a declared index path may be. The path is spliced into the index's
// name and into the SQL expression, so it is restricted to an identifier rather than
// escaped: a document that names a path with a quote or a brace in it is refused at load,
// not sanitised into a statement. The 40-character bound is Postgres' 63-byte identifier
// limit minus the index-name prefix and suffix, so a declared field's index name is never
// silently truncated into a name another field could also produce.
var pathPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,39}$`)

// ErrTooLarge: the value is larger than MaxBytes.
var ErrTooLarge = fmt.Errorf("ext: the value is larger than %d bytes", MaxBytes)

// Issue is one thing wrong with a value: where, as an RFC 6901 JSON pointer ("/elo" for a
// top-level field, "" for the whole object), and what. It is the same shape as the
// loadout's, so one client can render both.
type Issue struct {
	Pointer string `json:"pointer"`
	Message string `json:"message"`
}

// InvalidError is a value that does not follow the published schema. Issues lists every
// failure found, ordered by pointer.
type InvalidError struct {
	Issues []Issue
}

// Error names the first issue by pointer, which is what makes an unknown key a message
// that names the field ("/elo is not a declared extension field") rather than one that
// says "invalid".
func (e *InvalidError) Error() string {
	first := e.Issues[0]
	where := first.Pointer
	if where == "" {
		where = "(ext)"
	}
	return fmt.Sprintf("ext: %s %s", where, first.Message)
}

// Index is one declared index: the field to make queryable and the type to cast it to.
type Index struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

// Name is the Postgres index name for a declared path. It is derived rather than declared
// so that reconciliation can tell its own indexes from everything else on the table
// without a table of its own; indexNamePrefix is what it looks for.
func (i Index) Name() string { return indexNamePrefix + i.Path + "_idx" }

// Cast is the Postgres type an expression index over this field uses.
func (i Index) Cast() string {
	switch i.Type {
	case TypeNumber:
		return "numeric"
	case TypeInteger:
		return "bigint"
	case TypeString:
		return "text"
	case TypeBoolean:
		return "boolean"
	}
	return ""
}

// Expression is the indexed expression for this field, in the form CREATE INDEX takes.
//
// The parenthesis count is not decoration. An index element is either a column name or
// `( expression )`, so the outer pair is the element's own. Inside it, the cast has to be
// parenthesised as well: `((ext ->> 'elo')::numeric)` — one pair around the whole thing and
// one around the jsonb operator — is a syntax error at the "::" in Postgres, because the
// grammar closes the element at the first `)` that balances. The expression is therefore
// `(((ext ->> 'elo')::numeric))`, which is what pg_get_indexdef reports for such an index.
func (i Index) Expression() string {
	return fmt.Sprintf("(((%s)::%s))", jsonbField(i.Path), i.Cast())
}

// jsonbField is the expression that reads one top-level key as text.
func jsonbField(path string) string {
	return fmt.Sprintf("ext ->> '%s'", path)
}

// indexNamePrefix marks the indexes this package creates, so reconcile can drop one that
// is no longer declared without touching player_name_uq or an index added by hand.
const indexNamePrefix = "player_profile_ext_"

// document is the Config namespace's shape.
type document struct {
	Schema  json.RawMessage `json:"schema"`
	Indexes []Index         `json:"indexes"`
}

// Document is the extension document in force. It never changes after Parse or Default
// returns it, so it is safe to share between requests.
type Document struct {
	schema  *jsonschema.Schema
	indexes []Index

	// closed and declared describe the top level of the schema when it closes itself:
	// closed is true and declared holds the field names when the schema says
	// "additionalProperties": false and names properties without patternProperties.
	// They are used to report an unknown key by name instead of reporting the object,
	// and to refuse an index on a field the schema does not declare. The schema stays
	// the authority for everything else.
	closed   bool
	declared map[string]bool
}

// Default is the document for an instance that publishes none: no fields declared, closed,
// and no indexes. A non-empty value is refused against it rather than stored unvalidated,
// which is the point — silence from Config must not mean "anything goes".
func Default() *Document {
	d, err := Parse([]byte(`{"schema":{"type":"object","additionalProperties":false,"properties":{}}}`))
	if err != nil {
		// The default is a constant that compiles; a test asserts it, and a panic here
		// would be a programming error rather than a configuration one.
		panic("ext: the default document does not compile: " + err.Error())
	}
	return d
}

// Parse turns the namespace document into a Document. It refuses a document that is not
// the shape above, holds a schema that does not compile, holds a schema the empty object
// fails, or declares an index this package cannot build — so a document either works as a
// whole or is not used at all, and the last good one stays in force.
//
// The empty-object rule is the one that is not obvious: the column defaults to '{}' and a
// player who has never been written reads as `{}`, so a schema that refuses `{}` would
// describe a value the platform itself stores. Refusing it at load turns that into a
// rejected release instead of an unreadable profile later.
func Parse(raw []byte) (*Document, error) {
	if len(raw) > maxDocumentBytes {
		return nil, fmt.Errorf("the extension document is larger than %d bytes", maxDocumentBytes)
	}
	// IsValid rejects duplicate member names and invalid UTF-8, both of which a plain
	// Unmarshal lets through.
	if !jsontext.Value(raw).IsValid() {
		return nil, errors.New("the extension document is not valid JSON")
	}
	var doc document
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a misspelt member should fail loudly, not be ignored
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("the extension document does not have the expected shape: %w", err)
	}
	if len(doc.Schema) == 0 {
		return nil, errors.New("the extension document declares no schema")
	}

	schema, err := compile(doc.Schema)
	if err != nil {
		return nil, err
	}
	d := &Document{schema: schema}
	if err := d.readClosure(doc.Schema); err != nil {
		return nil, err
	}
	// The empty object must validate: it is what the column defaults to and what a
	// player with no extensions reads as.
	if err := schema.Validate(map[string]any{}); err != nil {
		return nil, fmt.Errorf(`the schema refuses the empty object, which is what a player with no extensions reads as: %w`, err)
	}
	if err := d.parseIndexes(doc.Indexes); err != nil {
		return nil, err
	}
	return d, nil
}

// readClosure records whether the schema closes its top level, and over which fields.
func (d *Document) readClosure(raw json.RawMessage) error {
	var top struct {
		AdditionalProperties json.RawMessage            `json:"additionalProperties"`
		Properties           map[string]json.RawMessage `json:"properties"`
		PatternProperties    map[string]json.RawMessage `json:"patternProperties"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("the schema is not a JSON object: %w", err)
	}
	// patternProperties makes "is this key declared" unanswerable without reimplementing
	// pattern matching, so the schema stays the only judge of an unknown key in that case.
	if len(top.PatternProperties) > 0 {
		return nil
	}
	if len(top.AdditionalProperties) == 0 || string(bytes.TrimSpace(top.AdditionalProperties)) != "false" {
		return nil
	}
	d.closed = true
	d.declared = make(map[string]bool, len(top.Properties))
	for k := range top.Properties {
		d.declared[k] = true
	}
	return nil
}

// parseIndexes checks the declared list and refuses anything reconcile could not build.
func (d *Document) parseIndexes(list []Index) error {
	if len(list) > maxIndexes {
		return fmt.Errorf("%d indexes are declared; at most %d are accepted", len(list), maxIndexes)
	}
	seen := make(map[string]bool, len(list))
	for i, ix := range list {
		if !pathPattern.MatchString(ix.Path) {
			return fmt.Errorf("index %d: path %q is not a field name (a letter or underscore, then up to 63 of those, digits or underscores)", i, ix.Path)
		}
		if seen[ix.Path] {
			return fmt.Errorf("index %d: path %q is declared twice", i, ix.Path)
		}
		seen[ix.Path] = true
		if ix.Cast() == "" {
			return fmt.Errorf("index %d: type %q is not one of %q, %q, %q or %q",
				i, ix.Type, TypeNumber, TypeInteger, TypeString, TypeBoolean)
		}
		// An index on a field the schema does not declare could never hold a value when
		// the schema closes itself; that is a document mistake worth refusing, because
		// the index would appear to work and answer nothing.
		if d.closed && !d.declared[ix.Path] {
			return fmt.Errorf("index %d: path %q is not one of the fields the schema declares", i, ix.Path)
		}
	}
	d.indexes = append(d.indexes, list...)
	return nil
}

// Indexes returns the declared indexes in document order. A copy is returned so a caller
// cannot change the document another request is reading.
func (d *Document) Indexes() []Index {
	return append([]Index(nil), d.indexes...)
}

// Validate checks obj, the JSON text of the `ext` value, against the schema in force. It
// returns nil when it follows the schema. Otherwise the error is ErrTooLarge or an
// *InvalidError carrying every failure and where it is.
//
// The value must be a JSON object at every level this checks: the column's CHECK states
// that an `ext` is an object, and a scalar or an array would pass a schema written
// without "type": "object", so the object requirement is this package's rather than the
// game's.
func (d *Document) Validate(obj []byte) error {
	if len(obj) > MaxBytes {
		return ErrTooLarge
	}
	if !jsontext.Value(obj).IsValid() {
		return invalid("", "is not valid JSON (duplicate member names and invalid UTF-8 are refused)")
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(obj))
	if err != nil {
		return invalid("", "is not valid JSON")
	}
	m, ok := inst.(map[string]any)
	if !ok {
		return invalid("", "must be a JSON object")
	}

	// An unknown key is reported by name. The schema still decides whether it is unknown:
	// this only runs when the schema itself closed its top level, so an instance that
	// publishes additionalProperties: true keeps the permissive answer it asked for.
	if d.closed {
		var unknown []Issue
		for k := range m {
			if !d.declared[k] {
				unknown = append(unknown, Issue{Pointer: "/" + k, Message: "is not a declared extension field"})
			}
		}
		if len(unknown) > 0 {
			sort.Slice(unknown, func(i, j int) bool { return unknown[i].Pointer < unknown[j].Pointer })
			return &InvalidError{Issues: unknown}
		}
	}

	if err := d.schema.Validate(inst); err != nil {
		issues := issuesOf(err)
		if len(issues) == 0 {
			// Not a verdict on the value: something went wrong inside the validator.
			return fmt.Errorf("ext: validate: %w", err)
		}
		return &InvalidError{Issues: issues}
	}
	return nil
}

// invalid builds an InvalidError with a single issue.
func invalid(at, msg string) error {
	return &InvalidError{Issues: []Issue{{Pointer: at, Message: msg}}}
}

// denyLoader is the compiler's URLLoader, the same one the loadout rules use: every
// external reference is an error, so a document cannot make Session read a local file or
// fetch a URL while compiling. Only the library's built-in meta-schemas resolve.
type denyLoader struct{}

func (denyLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("reference to %q is not allowed", url)
}

// compile compiles the document's schema.
func compile(raw json.RawMessage) (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("the schema is not valid JSON: %w", err)
	}
	if _, ok := doc.(map[string]any); !ok {
		return nil, errors.New("the schema must be a JSON object")
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	c.UseLoader(denyLoader{})
	const url = "urn:session:ext:player"
	if err := c.AddResource(url, doc); err != nil {
		return nil, fmt.Errorf("add schema: %w", err)
	}
	s, err := c.Compile(url)
	if err != nil {
		return nil, fmt.Errorf("the schema does not compile: %w", err)
	}
	return s, nil
}

var printer = message.NewPrinter(language.English)

// issuesOf flattens a validation error into its leaf failures, ordered by pointer and
// deduplicated, so the same value always gets the same answer. It is the loadout's
// function, restated because the two packages do not import each other.
func issuesOf(err error) []Issue {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return nil
	}
	var out []Issue
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			out = append(out, Issue{
				Pointer: jsonPointer(e.InstanceLocation),
				Message: e.ErrorKind.LocalizedString(printer),
			})
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Pointer != out[j].Pointer {
			return out[i].Pointer < out[j].Pointer
		}
		return out[i].Message < out[j].Message
	})
	deduped := make([]Issue, 0, len(out))
	for _, is := range out {
		if n := len(deduped); n > 0 && deduped[n-1] == is {
			continue
		}
		deduped = append(deduped, is)
	}
	return deduped
}

// jsonPointer renders an instance location as an RFC 6901 JSON pointer, escaping "~" and
// "/" inside each token.
func jsonPointer(tokens []string) string {
	var sb strings.Builder
	for _, t := range tokens {
		sb.WriteByte('/')
		sb.WriteString(strings.NewReplacer("~", "~0", "/", "~1").Replace(t))
	}
	return sb.String()
}
