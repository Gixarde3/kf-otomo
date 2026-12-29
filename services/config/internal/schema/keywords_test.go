package schema_test

import (
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// The table editor's keywords (design/17, CFG-F1). They carry meaning for the admin
// website, and validation must neither reject them nor act on them: a document is valid
// or invalid exactly as it would be without them. jsonschema v6 ignores keywords outside
// a declared vocabulary, which nothing else in this repository relies on, so this test
// is what notices if an upgrade starts treating them differently.
const annotated = `{
  "type": "object",
  "properties": {
    "rows": {
      "type": "array",
      "x-otomo-key": "id",
      "items": {
        "type": "object",
        "required": ["id"],
        "properties": {
          "id": { "type": "integer" },
          "kind": { "type": "integer", "x-otomo-labels": { "1": "Fire", "2": "Ice" } },
          "partner": { "type": "integer", "x-otomo-ref": { "namespace": "balance.partners", "table": "/rows" } },
          "icon": { "type": "string", "x-otomo-image": true }
        }
      }
    }
  }
}`

const plain = `{
  "type": "object",
  "properties": {
    "rows": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["id"],
        "properties": {
          "id": { "type": "integer" },
          "kind": { "type": "integer" },
          "partner": { "type": "integer" },
          "icon": { "type": "string" }
        }
      }
    }
  }
}`

func TestTableEditorKeywordsCompileAndAreIgnored(t *testing.T) {
	withKeywords, err := schema.Compile([]byte(annotated))
	if err != nil {
		t.Fatalf("Compile(annotated): %v", err)
	}
	without, err := schema.Compile([]byte(plain))
	if err != nil {
		t.Fatalf("Compile(plain): %v", err)
	}

	documents := []struct {
		name  string
		raw   string
		valid bool
	}{
		{"labelled value", `{"rows":[{"id":1,"kind":1}]}`, true},
		// An open enum: a value with no label is still valid.
		{"unlabelled value", `{"rows":[{"id":1,"kind":9}]}`, true},
		// Uniqueness and references are not jsonschema's job (CFG-F2, CFG-F3).
		{"duplicate keys", `{"rows":[{"id":1},{"id":1}]}`, true},
		{"dangling reference", `{"rows":[{"id":1,"partner":404}]}`, true},
		{"wrong type", `{"rows":[{"id":"one"}]}`, false},
		{"missing key", `{"rows":[{"kind":1}]}`, false},
	}

	for _, tt := range documents {
		t.Run(tt.name, func(t *testing.T) {
			gotWith, err := schema.Validate(withKeywords, []byte(tt.raw))
			if err != nil {
				t.Fatalf("Validate(annotated): %v", err)
			}
			gotWithout, err := schema.Validate(without, []byte(tt.raw))
			if err != nil {
				t.Fatalf("Validate(plain): %v", err)
			}
			if (len(gotWith) == 0) != tt.valid {
				t.Fatalf("annotated schema: valid = %v, want %v (issues %v)", len(gotWith) == 0, tt.valid, gotWith)
			}
			if len(gotWith) != len(gotWithout) {
				t.Fatalf("issues differ with the keywords present: %v vs %v", gotWith, gotWithout)
			}
		})
	}
}
