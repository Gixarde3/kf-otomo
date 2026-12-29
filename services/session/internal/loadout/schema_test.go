package loadout

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	schemaPath  = "schema/loadout.v1.schema.json"
	validPath   = "testdata/loadout.valid.json"
	invalidPath = "testdata/loadout.invalid.json"
)

// compileSchema compiles the version 1 schema the way the rest of the repo does (draft
// 2020-12). The schema has no $ref, so nothing is ever loaded from outside the file.
func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("the schema is not valid JSON: %v", err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource("urn:loadout:v1", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("urn:loadout:v1")
	if err != nil {
		t.Fatalf("the schema does not compile: %v", err)
	}
	return s
}

// failures validates raw and returns the JSON pointer of every leaf failure, or nil when
// the document is valid. "" is the document root, "/slots" the slots member.
func failures(t *testing.T, s *jsonschema.Schema, raw string) []string {
	t.Helper()
	inst, err := jsonschema.UnmarshalJSON(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("test document is not valid JSON: %v", err)
	}
	err = s.Validate(inst)
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("validation failed for a reason other than the document: %v", err)
	}
	var out []string
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			out = append(out, pointer(e.InstanceLocation))
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	return out
}

// pointer renders an instance location as an RFC 6901 JSON pointer; "" is the root.
func pointer(tokens []string) string {
	var sb strings.Builder
	for _, tok := range tokens {
		sb.WriteByte('/')
		sb.WriteString(strings.NewReplacer("~", "~0", "/", "~1").Replace(tok))
	}
	return sb.String()
}

func readFixture(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestTheValidFixtureIsAccepted(t *testing.T) {
	s := compileSchema(t)
	if got := failures(t, s, readFixture(t, validPath)); got != nil {
		t.Errorf("the valid fixture was rejected at %v", got)
	}
}

// TestTheInvalidFixtureIsRejectedWithAFieldPath is the ticket's "done when": a bad
// document is refused and the refusal names the field. The fixture has one defect,
// slots as a list instead of an object, so the path is exactly /slots.
func TestTheInvalidFixtureIsRejectedWithAFieldPath(t *testing.T) {
	s := compileSchema(t)
	got := failures(t, s, readFixture(t, invalidPath))
	if len(got) != 1 || got[0] != "/slots" {
		t.Errorf("failure paths = %q, want exactly [\"/slots\"]", got)
	}
}

func TestTheEnvelopeRules(t *testing.T) {
	s := compileSchema(t)

	tests := []struct {
		name string
		doc  string
		want []string // nil: accepted
	}{
		{
			name: "smallest document: provenance is optional and the open objects may be empty",
			doc:  `{"schema_version":1,"revision":0,"identity":{},"slots":{},"stats":{}}`,
		},
		{
			name: "revision is optional: Session writes it and ignores a submitted one",
			doc:  `{"schema_version":1,"identity":{},"slots":{},"stats":{}}`,
		},
		{
			name: "negative revision",
			doc:  `{"schema_version":1,"revision":-1,"identity":{},"slots":{},"stats":{}}`,
			want: []string{"/revision"},
		},
		{
			name: "a version other than 1 is not this schema",
			doc:  `{"schema_version":2,"revision":0,"identity":{},"slots":{},"stats":{}}`,
			want: []string{"/schema_version"},
		},
		{
			name: "schema_version must be a number",
			doc:  `{"schema_version":"1","revision":0,"identity":{},"slots":{},"stats":{}}`,
			want: []string{"/schema_version"},
		},
		{
			name: "an unknown top-level member is refused, so a typo does not pass silently",
			doc:  `{"schema_version":1,"revision":0,"identity":{},"slots":{},"stats":{},"stat":{}}`,
			want: []string{""},
		},
		{
			name: "a slot may hold a string, an integer, an object or nothing",
			doc:  `{"schema_version":1,"revision":0,"identity":{},"slots":{"a":"x","b":7,"c":{"id":"x","tier":2},"d":null},"stats":{}}`,
		},
		{
			name: "a slot cannot hold a boolean",
			doc:  `{"schema_version":1,"revision":0,"identity":{},"slots":{"a":true},"stats":{}}`,
			want: []string{"/slots/a"},
		},
		{
			name: "a stat must be a number",
			doc:  `{"schema_version":1,"revision":0,"identity":{},"slots":{},"stats":{"health":"high"}}`,
			want: []string{"/stats/health"},
		},
		{
			name: "identity must be an object",
			doc:  `{"schema_version":1,"revision":0,"identity":"Mira","slots":{},"stats":{}}`,
			want: []string{"/identity"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := failures(t, s, tt.doc)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Errorf("failure paths = %q, want %q", got, tt.want)
			}
		})
	}
}
