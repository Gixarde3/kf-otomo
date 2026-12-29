package rules

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// seedDir is where the Config service keeps the starter economy.rules namespace, relative to this
// package. The economy owns the document's meaning and Config ships its starter copy, so the two
// can drift; this test is what notices.
const seedDir = "../../../config/internal/seed/seed/economy.rules"

// TestSeedDraftLoadsAsEconomyRules loads the starter draft exactly as a release would carry it.
// It is skipped only when the repository layout is not there (a build context holding this module
// alone), which is the case the docs-dir test above also skips for.
func TestSeedDraftLoadsAsEconomyRules(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(seedDir, "draft.json"))
	if os.IsNotExist(err) {
		t.Skip("the config seed is not beside this module")
	}
	if err != nil {
		t.Fatal(err)
	}
	set, err := Load(map[string][]byte{NamespaceRules: raw}, "seed", "config")
	if err != nil {
		t.Fatalf("the seed draft does not load: %v", err)
	}
	if got := set.EntitlementKinds(); len(got) == 0 {
		t.Error("the seed draft declares no entitlement kind")
	}
	// The seed shows the declaration with neutral examples; they are what the draft's own writes
	// are held to.
	for _, name := range []string{"level", "durability"} {
		if _, ok := set.ItemAttrs().Field(name); !ok {
			t.Errorf("the seed draft does not declare the example attribute %q", name)
		}
	}
}

// TestSeedHooksDraftAndExampleLoad: the starter economy.hooks draft and its schema's example load
// beside the starter rules, so the documentation's example is one the economy accepts.
func TestSeedHooksDraftAndExampleLoad(t *testing.T) {
	hooksDir := filepath.Join(seedDir, "..", "economy.hooks")
	rulesRaw, err := os.ReadFile(filepath.Join(seedDir, "draft.json"))
	if os.IsNotExist(err) {
		t.Skip("the config seed is not beside this module")
	}
	if err != nil {
		t.Fatal(err)
	}
	draft, err := os.ReadFile(filepath.Join(hooksDir, "draft.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Load(map[string][]byte{NamespaceRules: rulesRaw, NamespaceHooks: draft}, "seed", "config"); err != nil {
		t.Fatalf("the seed hooks draft does not load: %v", err)
	}
	schema, err := os.ReadFile(filepath.Join(hooksDir, "schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Examples []json.RawMessage `json:"examples"`
	}
	if err := json.Unmarshal(schema, &s); err != nil || len(s.Examples) == 0 {
		t.Fatalf("schema examples: %v", err)
	}
	// The example's match entry names a class of its own; give the rules one so it resolves.
	rules := `{"currencies": ["gold"], "classes": {"daily.login": [{"currency": "gold", "amount": 1}]}}`
	if _, err := Load(map[string][]byte{NamespaceRules: []byte(rules), NamespaceHooks: s.Examples[0]}, "seed", "config"); err != nil {
		t.Errorf("the schema's example does not load: %v", err)
	}
}
