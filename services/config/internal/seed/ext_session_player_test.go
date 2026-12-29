package seed_test

import (
	"encoding/json"
	"io/fs"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/seed"
)

// TestExtSessionPlayerSeed pins the two halves of the extension declaration a game
// starts from: the seeded draft is still closed — it declares no fields, so every
// non-empty ext write is refused until a game publishes its own — and the example in
// the schema's `examples` is a document the schema accepts, so the copy an operator is
// pointed at is not one that fails the moment it is pasted.
func TestExtSessionPlayerSeed(t *testing.T) {
	namespaces, err := seed.Load(seed.FS)
	if err != nil {
		t.Fatalf("Load(embedded): %v", err)
	}
	var ext *seed.Namespace
	for i := range namespaces {
		if namespaces[i].Name == "ext.session.player" {
			ext = &namespaces[i]
		}
	}
	if ext == nil {
		t.Fatalf("Load returned %v, no ext.session.player", namespaceNames(namespaces))
	}

	var draft struct {
		Schema struct {
			Properties           map[string]json.RawMessage `json:"properties"`
			AdditionalProperties *bool                      `json:"additionalProperties"`
			Required             []string                   `json:"required"`
		} `json:"schema"`
		Indexes []json.RawMessage `json:"indexes"`
	}
	if err := json.Unmarshal(ext.Draft, &draft); err != nil {
		t.Fatalf("unmarshal draft: %v", err)
	}
	if len(draft.Schema.Properties) != 0 {
		t.Errorf("seeded draft declares %d fields, want none: the closed default is the safe one "+
			"for a column nobody has designed", len(draft.Schema.Properties))
	}
	if draft.Schema.AdditionalProperties == nil || *draft.Schema.AdditionalProperties {
		t.Error("seeded draft's schema does not set additionalProperties: false, so a non-empty ext " +
			"write would be accepted")
	}
	if len(draft.Schema.Required) != 0 || len(draft.Indexes) != 0 {
		t.Errorf("seeded draft requires %v and indexes %d fields, want neither",
			draft.Schema.Required, len(draft.Indexes))
	}

	rawSchema, err := fs.ReadFile(seed.FS, "ext.session.player/schema.json")
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var withExamples struct {
		Examples []json.RawMessage `json:"examples"`
	}
	if err := json.Unmarshal(rawSchema, &withExamples); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	if len(withExamples.Examples) == 0 {
		t.Fatal("schema carries no examples: the shape a game copies is undocumented")
	}
	compiled, err := schema.Compile(rawSchema)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	for i, example := range withExamples.Examples {
		issues, err := schema.Validate(compiled, example)
		if err != nil {
			t.Fatalf("example %d: %v", i, err)
		}
		if len(issues) > 0 {
			t.Errorf("example %d does not validate: %s: %s", i, issues[0].Pointer, issues[0].Message)
		}
	}
}
