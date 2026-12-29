package ext

import (
	"errors"
	"strings"
	"testing"
)

// published is a reference document: closed, three fields of different types, one index.
const published = `{
  "schema": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "elo":    { "type": "number" },
      "streak": { "type": "integer" },
      "flags":  { "type": "array", "items": { "type": "string" } }
    }
  },
  "indexes": [ { "path": "elo", "type": "number" } ]
}`

func mustParse(t *testing.T, doc string) *Document {
	t.Helper()
	d, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return d
}

// TestDefaultDeclaresNothing is the guardrail the design asks for in words: an instance that
// publishes no document has declared no fields, and a write carrying one is refused rather
// than stored unvalidated.
func TestDefaultDeclaresNothing(t *testing.T) {
	d := Default()
	if got := d.Indexes(); len(got) != 0 {
		t.Fatalf("Default declares %v indexes, want none", got)
	}
	if err := d.Validate([]byte(`{}`)); err != nil {
		t.Fatalf("the empty object against the default = %v, want nil", err)
	}

	err := d.Validate([]byte(`{"elo":1234.5}`))
	var invalid *InvalidError
	if !errors.As(err, &invalid) {
		t.Fatalf("a non-empty value against the default = %v, want an *InvalidError", err)
	}
	if len(invalid.Issues) != 1 || invalid.Issues[0].Pointer != "/elo" {
		t.Fatalf("issues = %+v, want one at /elo", invalid.Issues)
	}
	if !strings.Contains(err.Error(), "elo") {
		t.Errorf("the message %q does not name the field", err.Error())
	}
}

// TestValidateAcceptsADeclaredValue is the happy path: the shape is the published schema's
// and every declared type passes.
func TestValidateAcceptsADeclaredValue(t *testing.T) {
	d := mustParse(t, published)
	for _, value := range []string{
		`{}`,
		`{"elo":1234.5}`,
		`{"elo":0,"streak":-3,"flags":["a","b"]}`,
		`{"streak":7}`,
	} {
		if err := d.Validate([]byte(value)); err != nil {
			t.Errorf("Validate(%s) = %v, want nil", value, err)
		}
	}
}

// TestValidateNamesAnUnknownField is the acceptance criterion that a misspelt key is refused
// by name: the pointer and the message both carry it, so a client can put the error next to
// the field it sent.
func TestValidateNamesAnUnknownField(t *testing.T) {
	d := mustParse(t, published)
	err := d.Validate([]byte(`{"elo":1200,"eloo":1300}`))
	var invalid *InvalidError
	if !errors.As(err, &invalid) {
		t.Fatalf("Validate = %v, want an *InvalidError", err)
	}
	if len(invalid.Issues) != 1 {
		t.Fatalf("issues = %+v, want exactly the unknown field", invalid.Issues)
	}
	if got := invalid.Issues[0].Pointer; got != "/eloo" {
		t.Errorf("pointer = %q, want /eloo", got)
	}
	if msg := invalid.Issues[0].Message; !strings.Contains(msg, "not a declared extension field") {
		t.Errorf("message = %q, want it to say the field is not declared", msg)
	}
}

// TestValidateReportsEveryUnknownFieldAtOnce: a caller that sends three new fields learns
// about three, not one per round trip.
func TestValidateReportsEveryUnknownFieldAtOnce(t *testing.T) {
	d := mustParse(t, published)
	err := d.Validate([]byte(`{"eloo":1,"strek":2,"flags":[]}`))
	var invalid *InvalidError
	if !errors.As(err, &invalid) {
		t.Fatalf("Validate = %v, want an *InvalidError", err)
	}
	got := make([]string, 0, len(invalid.Issues))
	for _, is := range invalid.Issues {
		got = append(got, is.Pointer)
	}
	if strings.Join(got, ",") != "/eloo,/strek" {
		t.Fatalf("pointers = %v, want /eloo and /strek ordered", got)
	}
}

// TestValidateRefusesTheWrongType is the schema's own judgement, at the field's pointer.
func TestValidateRefusesTheWrongType(t *testing.T) {
	d := mustParse(t, published)
	err := d.Validate([]byte(`{"elo":"high"}`))
	var invalid *InvalidError
	if !errors.As(err, &invalid) {
		t.Fatalf("Validate = %v, want an *InvalidError", err)
	}
	if invalid.Issues[0].Pointer != "/elo" {
		t.Errorf("pointer = %q, want /elo", invalid.Issues[0].Pointer)
	}
}

// TestAdditionalPropertiesTrueIsTheSchemasAnswer is the honest line between what otomo
// enforces and what the instance declares. otomo does not close the object itself: a
// document that says additionalProperties: true accepts an unknown key, and one that closes
// refuses it. What does not change is that the declared fields are still validated.
func TestAdditionalPropertiesTrueIsTheSchemasAnswer(t *testing.T) {
	d := mustParse(t, `{"schema":{"type":"object","additionalProperties":true,
		"properties":{"elo":{"type":"number"}}}}`)

	if err := d.Validate([]byte(`{"elo":1200,"anything":{"nested":[1,2]}}`)); err != nil {
		t.Errorf("an open schema refused an unknown key: %v", err)
	}
	if err := d.Validate([]byte(`{"elo":"high"}`)); err == nil {
		t.Error("an open schema accepted the wrong type for a declared field")
	}
}

// TestValidateRefusesTheWrongShape covers what is otomo's rule rather than the instance's:
// an ext is a JSON object, because the column's CHECK says so.
func TestValidateRefusesTheWrongShape(t *testing.T) {
	d := mustParse(t, `{"schema":{"type":"object"}}`)
	for _, value := range []string{`[]`, `"elo"`, `null`, `12`, `{"a":1,"a":2}`, `{`} {
		if err := d.Validate([]byte(value)); err == nil {
			t.Errorf("Validate(%s) = nil, want a refusal", value)
		}
	}
}

// TestValidateRefusesAValueOverTheCap: the size cap is otomo's, and it is checked before the
// schema so a value sized to be a document is refused whatever a game's schema allows.
func TestValidateRefusesAValueOverTheCap(t *testing.T) {
	d := mustParse(t, `{"schema":{"type":"object","additionalProperties":true}}`)
	long := `{"blob":"` + strings.Repeat("a", MaxBytes) + `"}`
	if err := d.Validate([]byte(long)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Validate(over the cap) = %v, want ErrTooLarge", err)
	}
	if err := d.Validate([]byte(`{}`)); err != nil {
		t.Errorf("Validate({}) = %v, want nil", err)
	}
}

// TestParseRefusesBadDocuments: a document either works as a whole or is not used at all, so
// the loader can keep the last good one.
func TestParseRefusesBadDocuments(t *testing.T) {
	tooMany := `{"schema":{"type":"object"},"indexes":[` +
		strings.Repeat(`{"path":"a","type":"string"},`, maxIndexes) + `{"path":"b","type":"string"}]}`

	for name, doc := range map[string]string{
		"no schema":                      `{}`,
		"a schema that is not an object": `{"schema":[]}`,
		"a schema the compiler refuses":  `{"schema":{"type":"nonsense"}}`,
		"an external reference":          `{"schema":{"$ref":"http://example.com/x.json"}}`,
		"a schema that refuses {}": `{"schema":{"type":"object","required":["elo"],
			"properties":{"elo":{"type":"number"}}}}`,
		"an unknown member":      `{"schema":{"type":"object"},"fields":{}}`,
		"duplicate JSON members": `{"schema":{"type":"object"},"schema":{"type":"object"}}`,
		"not JSON at all":        `nope`,
		"an index with no type":  `{"schema":{"type":"object"},"indexes":[{"path":"elo"}]}`,
		"an index of an object field": `{"schema":{"type":"object"},
			"indexes":[{"path":"elo","type":"object"}]}`,
		"an index path that is not an identifier": `{"schema":{"type":"object"},
			"indexes":[{"path":"el'o","type":"number"}]}`,
		"an index path declared twice": `{"schema":{"type":"object"},
			"indexes":[{"path":"elo","type":"number"},{"path":"elo","type":"integer"}]}`,
		"an index on a field the closed schema does not declare": `{"schema":{"type":"object",
			"additionalProperties":false,"properties":{"streak":{"type":"integer"}}},
			"indexes":[{"path":"elo","type":"number"}]}`,
		"too many indexes": tooMany,
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: Parse = nil, want a refusal", name)
		}
	}
}

// TestParseAcceptsAnEmptyIndexList: a document may declare fields and no indexes; the
// indexes are the instance's choice to pay for.
func TestParseAcceptsAnEmptyIndexList(t *testing.T) {
	d := mustParse(t, `{"schema":{"type":"object","additionalProperties":false,
		"properties":{"elo":{"type":"number"}}}}`)
	if len(d.Indexes()) != 0 {
		t.Errorf("indexes = %v, want none", d.Indexes())
	}
	if err := d.Validate([]byte(`{"elo":1}`)); err != nil {
		t.Errorf("Validate = %v, want nil", err)
	}
}

// TestIndexSQL is the DDL a declared field becomes: the name is derived, the cast follows the
// declared type, and the expression is the one Postgres writes for an index on a jsonb field.
func TestIndexSQL(t *testing.T) {
	cases := []struct {
		index Index
		name  string
		cast  string
	}{
		{Index{Path: "elo", Type: TypeNumber}, "player_profile_ext_elo_idx", "numeric"},
		{Index{Path: "streak", Type: TypeInteger}, "player_profile_ext_streak_idx", "bigint"},
		{Index{Path: "name", Type: TypeString}, "player_profile_ext_name_idx", "text"},
		{Index{Path: "flagged", Type: TypeBoolean}, "player_profile_ext_flagged_idx", "boolean"},
	}
	for _, c := range cases {
		if got := c.index.Name(); got != c.name {
			t.Errorf("%s: Name = %q, want %q", c.index.Path, got, c.name)
		}
		if got := c.index.Cast(); got != c.cast {
			t.Errorf("%s: Cast = %q, want %q", c.index.Path, got, c.cast)
		}
		want := "(((ext ->> '" + c.index.Path + "')::" + c.cast + "))"
		if got := c.index.Expression(); got != want {
			t.Errorf("%s: Expression = %q, want %q", c.index.Path, got, want)
		}
	}
}
